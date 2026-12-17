#!/usr/bin/env python3
"""Local GM Pay quote worker. Explicit opt-in creates pending checkouts only. No exchange API."""
import argparse
import contextlib
from datetime import datetime, timezone
import hashlib
import io
import json
import os
from pathlib import Path
import re
from decimal import Decimal
import socketserver
import sys
import uuid

import getcodex_topup_probe as probe


def minor_units(raw):
    if isinstance(raw, str) and raw.isascii() and raw.isdigit() and len(raw) <= 18:
        return int(raw)
    if type(raw) is int and raw >= 0:
        return raw
    raise ValueError("invalid minor amount")


def lookup(key, order_id):
    path = "/topups"
    for _ in range(5):
        page = probe.api(key, path)
        for row in page["items"]:
            if row["id"] == order_id:
                return row
        if not page.get("older"):
            break
        path = "/topups?before=" + str(uuid.UUID(page["older"]))
    raise ValueError("unknown checkout")


def checked_row(key, order_id, amount):
    row = lookup(key, order_id)
    if (row["currency"] != "USD" or minor_units(row["amountMinor"]) != amount
            or row["provider"] != "gmpay"):
        raise ValueError("invalid checkout")
    return row


def pending(key, order_id, amount):
    row = checked_row(key, order_id, amount)
    expires = datetime.fromisoformat(row["expiresAt"].replace("Z", "+00:00"))
    if row["status"] != "PENDING" or expires <= datetime.now(timezone.utc):
        raise ValueError("inactive checkout")
    return row["expiresAt"]


def preview(req, config):
    trace = uuid.UUID(req["trace"])
    minor = req["minor"]
    if (req["connection"] != config.connection or req["wallet"] != config.wallet
            or type(minor) is not int or minor < 500):
        raise ValueError("request outside configured limits")
    key = getattr(config, "session_key", None) or probe.read_key()
    folder = probe.HOME / "getcodex-probes"
    case = "proc-" + trace.hex
    path = folder / (case + ".json")
    if req.get("action") in ("status", "verify"):
        intent = json.loads(path.read_text())
        if (intent["owner"] != hashlib.sha256(key.encode()).hexdigest()
                or minor_units(intent["body"]["amountMinor"]) != minor
                or (req.get("id") and req["id"] != intent["id"])):
            raise ValueError("wrong checkout")
        if req["action"] == "verify":
            wallet = probe.api(key, "/wallet")
            if (req["id"] != intent["id"] or wallet["currency"] != "USD"
                    or minor_units(wallet["available"]) != intent["balance"]
                    or intent["binding"] != [config.connection, config.wallet]):
                raise ValueError("checkout changed")
            return dict(intent["quote"], id=intent["id"], expires_at=pending(key, intent["id"], minor))
        row = checked_row(key, intent["id"], minor)
        return dict(id=row["id"], status=row["status"])
    if "action" in req:
        raise ValueError("unknown action")
    if config.max_minor is not None and minor > config.max_minor:
        raise ValueError("checkout exceeds optional limit")
    wallet = probe.api(key, "/wallet")
    if wallet["currency"] != "USD" or minor_units(wallet["available"]) != req["balance"]:
        raise ValueError("wallet snapshot mismatch")
    # Do not open a second checkout while another one can still receive funds.
    folder.mkdir(mode=0o700, parents=True, exist_ok=True)
    active = folder / "active-procurement.json"
    if active.exists():
        last = json.loads(active.read_text())
        if last["trace"] != trace.hex:
            prior = lookup(key, last["id"])
            # The worker only opens unpaid quotes. A closed window frees the
            # quote slot for a different order but never proves a payment.
            if prior["status"] not in ("CREDITED", "WINDOW_CLOSED"):
                raise ValueError("pending checkout")
    # Use the same durable case and idempotency key across process restarts.
    create = str(minor)
    if path.exists():
        if json.loads(path.read_text())["body"]["amountMinor"] != create:
            raise ValueError("intent changed")
        create = None
    # Pin the network selection flow to GM Pay even when the default channel changes.
    args = argparse.Namespace(case=case, create=create, provider="gmpay")
    with contextlib.redirect_stdout(io.StringIO()):
        url = probe.topup(key, args)
        parsed = probe.urlsplit(url)
        if parsed.scheme != "https" or parsed.netloc != "gmpay.getcodex.plus":
            raise ValueError("unexpected gateway")
        order_id = json.loads(path.read_text())["id"]
        probe.save(active, dict(trace=trace.hex, id=order_id))
        pending(key, order_id, minor)
        quote = probe.checkout(url, False, 50, confirm_bsc=True)
    if (quote["asset"] != "USDT" or quote["network"] != "BEP20"
            or not re.fullmatch(r"0x[0-9a-fA-F]{40}", quote["address"])
            or int(quote["address"], 16) == 0
            or not re.fullmatch(r"[0-9]{1,12}(?:\.[0-9]{1,8})?", quote["amount"])
            or Decimal(quote["amount"]) <= 0):
        raise ValueError("invalid USDT/BSC quote")
    expires = pending(key, order_id, minor)
    intent = json.loads(path.read_text())
    if "quote" in intent and (intent["quote"] != quote or intent["balance"] != req["balance"]
                              or intent["binding"] != [config.connection, config.wallet]):
        raise ValueError("quote changed")
    probe.save(path, dict(intent, quote=quote, balance=req["balance"], binding=[config.connection, config.wallet]))
    return dict(quote, id=order_id, expires_at=expires)


class Handler(socketserver.StreamRequestHandler):
    def handle(self):
        self.connection.settimeout(5)
        try:
            req = json.loads(self.rfile.readline(1024))
            result = preview(req, self.server.config)
        except Exception as exc:
            # Do not include the URL, HTTP response, key or browser diagnostics.
            print("Quote unavailable", type(exc).__name__, flush=True)
            result = {}
        with contextlib.suppress(OSError):
            self.wfile.write(json.dumps(result).encode() + b"\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--socket", required=True, type=Path)
    parser.add_argument("--connection", required=True, type=int, help="Lexcard connection ID")
    parser.add_argument("--wallet", required=True, type=int, help="Verified upstream procurement user ID")
    parser.add_argument("--max-minor", type=int, help="optional ceiling in USD cents")
    parser.add_argument("--create-pending-orders", action="store_true", required=True,
                        help="Enable real unpaid orders after independently confirming the wallet binding")
    parser.add_argument("--key-stdin", action="store_true", help="Read a single API key from stdin without saving it")
    config = parser.parse_args()
    if (min(config.connection, config.wallet) <= 0 or not config.socket.is_absolute()
            or (config.max_minor is not None and config.max_minor < 500)):
        parser.error("invalid connection, wallet, amount or socket")
    os.umask(0o077)
    if config.key_stdin:
        config.session_key = probe.validate_key(sys.stdin.readline(512))
    else:
        probe.read_key()
    # Run one checkout at a time. No TCP listener, exchange keys or payment methods.
    with socketserver.UnixStreamServer(str(config.socket), Handler) as server:
        server.config = config
        try:
            server.serve_forever()
        finally:
            config.socket.unlink(missing_ok=True)


if __name__ == "__main__":
    main()

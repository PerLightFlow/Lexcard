#!/usr/bin/env python3
"""Submit and reconcile real Binance spot USDT/BSC withdrawals for verified GetCodex checkouts."""
import argparse
from datetime import datetime, timezone
import hashlib
import hmac
import socket
from urllib.parse import urlencode
import json
import os
from pathlib import Path
import re
import socketserver
import sqlite3
import sys
import uuid

import binance_permission_probe as api

from binance_preflight import Blocked, USDT, estimate, number, require, snapshot, units

APPLY = "/sapi/v1/capital/withdraw/apply"
HISTORY = "/sapi/v1/capital/withdraw/history"


def signed(pair, endpoint, params, expiry=None):
    require(endpoint in (APPLY, HISTORY), "endpoint")
    timestamp = int(api.request()["serverTime"])
    if endpoint == APPLY:
        require(expiry.timestamp() * 1000 > timestamp + 5000, "expiry")
    body = urlencode(dict(params, recvWindow=5000, timestamp=timestamp))
    body += "&signature=" + hmac.new(pair[1].encode(), body.encode(), hashlib.sha256).hexdigest()
    conn = api.http.client.HTTPSConnection(api.HOST, timeout=12)
    try:
        headers = {"X-MBX-APIKEY": pair[0]}
        if endpoint == APPLY:
            headers["Content-Type"] = "application/x-www-form-urlencoded"
            conn.request("POST", endpoint, body=body, headers=headers)
        else:
            conn.request("GET", endpoint + "?" + body, headers=headers)
        response = conn.getresponse()
        raw = response.read(65537)
        if response.status != 200 or len(raw) > 65536:
            raise api.CheckError("unexpected response")
        return json.loads(raw)
    finally:
        conn.close()


def expires(req):
    return datetime.fromisoformat(req["expires_at"].replace("Z", "+00:00"))


def verify(req, config):
    check = {k: req[k] for k in ("id", "connection", "wallet", "trace", "minor")}
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(50)
        sock.connect(str(config.quote_socket))
        sock.sendall(json.dumps(dict(check, action="verify")).encode() + b"\n")
        with sock.makefile("rb") as stream:
            quote = json.loads(stream.readline(2048))
    require(all(req[k] == quote.get(k) for k in ("id", "address", "asset", "network", "amount"))
            and expires(req) == expires(quote), "quote_changed")


def initialize(db):
    db.row_factory = sqlite3.Row
    db.execute("""CREATE TABLE IF NOT EXISTS withdrawals(
        trace TEXT PRIMARY KEY, provider TEXT NOT NULL UNIQUE, digest TEXT NOT NULL,
        fee TEXT NOT NULL, gross TEXT NOT NULL, status TEXT NOT NULL,
        withdrawal_id TEXT DEFAULT '', tx_id TEXT DEFAULT '', created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP)""")


def identifier(value):
    return isinstance(value, str) and re.fullmatch("[a-zA-Z0-9_-]{1,100}", value)


def reconcile(row, req, pair, ref):
    rows = signed(pair, HISTORY, dict(coin="USDT", withdrawOrderId=ref))
    if not isinstance(rows, list) or len(rows) != 1:
        return "unknown", row["withdrawal_id"], ""
    item = rows[0]
    wid = item["id"]
    if (not identifier(wid) or (row["withdrawal_id"] and row["withdrawal_id"] != wid)
            or item["withdrawOrderId"] != ref or item["coin"] != "USDT" or item["network"] != "BSC"
            or item["address"].lower() != req["address"].lower() or item["walletType"] != 0
            or item["transferType"] != 0 or type(item["status"]) is not int):
        return "unknown", row["withdrawal_id"], ""
    if item["status"] in (1, 3):
        return "failed", wid, ""
    if item["status"] in (0, 2, 4):
        return "processing", wid, ""
    if (item["status"] == 6 and number(item["amount"]) == number(req["amount"])
            and number(item["transactionFee"]) == number(row["fee"])
            and re.fullmatch("0x[a-fA-F0-9]{64}", item["txId"])):
        return "completed", wid, item["txId"]
    return "unknown", wid, ""


def fund(db, req, config, pair):
    require(req["connection"] == config.connection and req["wallet"] == config.wallet, "binding")
    action = req["action"]
    require(action in ("submit", "status"), "action")
    trace = uuid.UUID(req["trace"]).hex
    provider = uuid.UUID(req["id"]).hex
    ref = "lc" + trace
    intent = {k: v for k, v in req.items() if k != "action"}
    intent["expires_at"] = expires(req).astimezone(timezone.utc).isoformat()
    digest = hashlib.sha256(json.dumps(intent, sort_keys=True).encode()).hexdigest()
    row = db.execute("SELECT * FROM withdrawals WHERE trace=? OR provider=?", (trace, provider)).fetchone()
    if row is not None and row["digest"] != digest:
        return dict(status="unknown", reason="intent_conflict")
    submit = row is None and action == "submit"
    if submit:
        try:
            fee, gross = estimate(req, config, lambda: snapshot(pair))
            units(fee)
            units(gross)
            verify(req, config)
        except Blocked:
            raise
        except Exception:
            raise Blocked("preflight_unavailable") from None
        # Commit before the only POST. Crashes after this point permit history queries only.
        with db:
            db.execute("BEGIN IMMEDIATE")
            if db.execute("SELECT 1 FROM withdrawals WHERE trace=? OR provider=?", (trace, provider)).fetchone():
                return dict(status="unknown", reason="concurrent_request")
            require(not db.execute("SELECT 1 FROM withdrawals WHERE status NOT IN ('failed','completed')").fetchone(),
                    "unresolved_withdrawal")
            db.execute("INSERT INTO withdrawals(trace,provider,digest,fee,gross,status) VALUES(?,?,?,?,?,?)",
                       (trace, provider, digest, format(fee, "f"), format(gross, "f"), "unknown"))
        row = db.execute("SELECT * FROM withdrawals WHERE trace=?", (trace,)).fetchone()
    if row is None:
        return dict(status="unknown", reason="missing_record")
    status, wid, tx = row["status"], row["withdrawal_id"], row["tx_id"]
    if status not in ("completed", "failed"):
        try:
            if submit:
                result = signed(pair, APPLY, dict(coin="USDT", network="BSC", address=req["address"],
                                amount=row["gross"], walletType=0, withdrawOrderId=ref), expires(req))
                if identifier(result.get("id")):
                    status, wid = "processing", result["id"]
            else:
                status, wid, tx = reconcile(row, req, pair, ref)
        except Blocked as exc:
            status = "failed" if submit and str(exc) == "expiry" else "unknown"
        except Exception:
            status = "unknown"
        with db:
            db.execute("""UPDATE withdrawals SET status=?, withdrawal_id=?, tx_id=?
                          WHERE trace=? AND status NOT IN ('failed','completed')""", (status, wid, tx, trace))
    return dict(status=status, withdrawal_id=wid, tx_id=tx, fee=row["fee"], gross=row["gross"])


class Handler(socketserver.StreamRequestHandler):
    def handle(self):
        self.connection.settimeout(5)
        try:
            req = json.loads(self.rfile.readline(2048))
            if req == {"action": "overview"}:
                from binance_preflight import inspect
                import time
                cached = getattr(self.server, "overview_cache", None)
                if not cached or time.monotonic() - cached[0] >= 30:
                    report = inspect(api.credentials(), "5")
                    result = {k: format(report[k], "f") for k in ("spot_free", "minimum", "fee", "shortfall")}
                    result["checked_at"] = report["checked_at"]
                    result["checks"] = ",".join(report["checks_failed"])
                    self.server.overview_cache = (time.monotonic(), result)
                else:
                    result = cached[1]
            else:
                result = fund(self.server.db, req, self.server.config, api.credentials())
        except Blocked as exc:
            result = dict(status="blocked", reason=str(exc))
        except Exception:
            result = dict(status="unknown")
        try:
            self.wfile.write(json.dumps(result).encode() + b"\n")
        except OSError:
            pass


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--socket", type=Path, required=True)
    parser.add_argument("--connection", required=True, type=int)
    parser.add_argument("--wallet", required=True, type=int)
    parser.add_argument("--quote-socket", type=Path, required=True)
    parser.add_argument("--enable-withdrawals", action="store_true", required=True)
    config = parser.parse_args()
    if not config.quote_socket.is_absolute() or config.quote_socket == config.socket:
        parser.error("invalid quote socket")
    if not config.socket.is_absolute() or min(config.connection, config.wallet) <= 0:
        parser.error("invalid socket or wallet binding")
    os.umask(0o077)
    api.credentials()
    db = sqlite3.connect(api.DIRECTORY / "withdrawals.sqlite3")
    try:
        initialize(db)
        with socketserver.UnixStreamServer(str(config.socket), Handler) as server:
            server.config, server.db = config, db
            try:
                server.serve_forever()
            finally:
                config.socket.unlink(missing_ok=True)
    finally:
        db.close()


if __name__ == "__main__":
    try:
        main()
    except (api.CheckError, Blocked, OSError, sqlite3.Error):
        sys.exit("Unable to start funding worker. Check the socket, credential permissions and binding.")

#!/usr/bin/env python3
"""Synchronize the GetCodex USD connection on a Lexcard SQLite installation."""
import argparse
import http.client
import json
import os
import re
import sqlite3
import tempfile
from datetime import datetime, timedelta, timezone
from decimal import Decimal, ROUND_CEILING, ROUND_HALF_UP
from pathlib import Path


def fetch():
    client = http.client.HTTPSConnection("getcodex.plus", timeout=12)
    try:
        client.request("GET", "/api/v1/exchange-rates", headers={
            "User-Agent": "Lexcard-GetCodex-FX/1.0", "Accept": "application/json"})
        response = client.getresponse()
        body = response.read(262145)
        if response.status != 200 or len(body) > 262144:
            raise ValueError("exchange rates unavailable")
        return json.loads(body)
    finally:
        client.close()


def quote(data, now):
    row, = [r for r in data["rates"] if r["currency"] == "CNY"]
    expires = datetime.fromisoformat(row["expiresAt"].replace("Z", "+00:00"))
    if (data["currency"] != "USD" or not now < expires <= now + timedelta(days=2)
            or not re.fullmatch(r"[1-9][0-9]{8}", row["factorE8"])
            or row["rounding"] != {"digits": 2, "mode": "half-up"}):
        raise ValueError("invalid or expired USD/CNY quote")
    return dict(base="USD", currency="CNY", factorE8=row["factorE8"], expiresAt=row["expiresAt"])


def apply(db, connection, fx):
    rate = Decimal(fx["factorE8"]).scaleb(-8)
    with db:
        db.execute("BEGIN IMMEDIATE")
        site = db.execute("SELECT value_json FROM settings WHERE key='site_config'").fetchone()
        if not site or json.loads(site[0]).get("currency") != "CNY":
            raise ValueError("expected a CNY storefront")
        row = db.execute("""SELECT exchange_rate,price_markup_percent,price_rounding_mode,category_markups
            FROM site_connections WHERE id=? AND rtrim(base_url,'/')='https://getcodex.plus'
            AND status='active' AND auto_sync_price=1 AND deleted_at IS NULL""", (connection,)).fetchone()
        if not row or row[2] != "ceil_int" or (row[3] and json.loads(row[3])):
            raise ValueError("connection or pricing policy changed")
        previous, markup = (Decimal(str(v)) for v in row[:2])
        if markup <= 0 or not previous * Decimal("0.9") <= rate <= previous * Decimal("1.1"):
            raise ValueError("check markup or unexpected FX change")
        rows = db.execute("""SELECT p.id,s.id,m.upstream_price,s.price_amount,s.cost_price_amount,p.wholesale_prices
            FROM product_mappings pm JOIN sku_mappings m ON pm.id=m.product_mapping_id
            JOIN product_skus s ON s.id=m.local_sku_id AND s.product_id=pm.local_product_id
            JOIN products p ON p.id=s.product_id
            WHERE pm.connection_id=? AND pm.is_active=1 AND pm.deleted_at IS NULL
            AND m.deleted_at IS NULL AND s.deleted_at IS NULL AND p.deleted_at IS NULL
            AND s.is_active=1""", (connection,)).fetchall()
        if not rows or len(set(r[1] for r in rows)) != len(rows):
            raise ValueError("missing or ambiguous active mappings")
        products = {}
        changed = 0
        for pid, sid, upstream, price, cost, tiers in rows:
            raw = Decimal(str(upstream)) * rate
            if not raw.is_finite() or raw <= 0 or (tiers and json.loads(tiers)):
                raise ValueError("invalid cost or unsupported wholesale prices")
            # Mirror CalculateLocalPrice: apply markup before rounding the cost.
            sale = (raw * (1 + markup / 100)).to_integral_value(rounding=ROUND_CEILING)
            local = raw.quantize(Decimal("0.01"), rounding=ROUND_HALF_UP)
            products.setdefault(pid, []).append((sale, local))
            if (Decimal(str(price)), Decimal(str(cost))) != (sale, local):
                db.execute("""UPDATE product_skus SET price_amount=?,cost_price_amount=?,
                    updated_at=CURRENT_TIMESTAMP WHERE id=?""", (int(sale), str(local), sid))
                changed += 1
        for pid, prices in products.items():
            count = db.execute("""SELECT count(*) FROM product_skus WHERE product_id=?
                AND deleted_at IS NULL AND is_active=1""", (pid,)).fetchone()[0]
            if count != len(prices):
                raise ValueError("incomplete SKU mapping")
            sale, local = min(prices)
            db.execute("""UPDATE products SET price_amount=:sale,cost_price_amount=:cost,updated_at=CURRENT_TIMESTAMP
                WHERE id=:pid AND (price_amount<>:sale OR cost_price_amount<>:cost)""",
                       {"sale": int(sale), "cost": str(local), "pid": pid})
        if previous != rate:
            db.execute("UPDATE site_connections SET exchange_rate=?,updated_at=CURRENT_TIMESTAMP WHERE id=?",
                       (str(rate), connection))
    return len(products), len(rows), changed


def sync(root, connection, data):
    fx = quote(data, datetime.now(timezone.utc))
    target = root / "uploads" / "lexcard-usd-cny.json"
    with tempfile.NamedTemporaryFile(dir=target.parent, delete=False) as tmp:
        tmp.write(json.dumps(fx, separators=(",", ":")).encode())
        tmp.flush()
        os.fsync(tmp.fileno())
        os.fchmod(tmp.fileno(), 0o644)
    try:
        db = sqlite3.connect((root / "db/dujiao.db").as_uri() + "?mode=rw", uri=True, timeout=10)
        try:
            results = apply(db, connection, fx)
        finally:
            db.close()
        os.replace(tmp.name, target)
    finally:
        Path(tmp.name).unlink(missing_ok=True)
    print("USD/CNY", Decimal(fx["factorE8"]).scaleb(-8), "products=%d skus=%d updated=%d" % results)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", required=True, type=Path)
    parser.add_argument("--connection", required=True, type=int)
    args = parser.parse_args()
    sync(args.root.resolve(), args.connection, fetch())

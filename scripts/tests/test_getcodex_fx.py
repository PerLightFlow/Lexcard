import json
import sqlite3
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import getcodex_fx as fx


class SyncTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        (self.root / "db").mkdir()
        (self.root / "uploads").mkdir()
        self.target = self.root / "uploads/lexcard-usd-cny.json"
        self.db = sqlite3.connect(self.root / "db/dujiao.db")
        self.addCleanup(self.db.close)
        self.db.executescript("""
        CREATE TABLE settings(key,value_json);
        INSERT INTO settings VALUES('site_config','{"currency":"CNY"}');
        CREATE TABLE site_connections(id,base_url,status,auto_sync_price,deleted_at,exchange_rate numeric,
            price_markup_percent,price_rounding_mode,category_markups,updated_at);
        INSERT INTO site_connections VALUES(2,'https://getcodex.plus','active',1,NULL,6.7,5,'ceil_int',NULL,NULL);
        CREATE TABLE product_mappings(id,connection_id,local_product_id,is_active,deleted_at);
        INSERT INTO product_mappings VALUES(1,2,10,1,NULL),(2,1,11,1,NULL);
        CREATE TABLE sku_mappings(product_mapping_id,local_sku_id,upstream_price,deleted_at);
        INSERT INTO sku_mappings VALUES(1,20,15.77,NULL),(1,21,4.16,NULL),(2,22,9,NULL);
        CREATE TABLE product_skus(id,product_id,price_amount numeric,cost_price_amount numeric,is_active,deleted_at,updated_at);
        INSERT INTO product_skus VALUES(20,10,17,15.77,1,NULL,NULL),(21,10,5,4.16,1,NULL,NULL),(22,11,9,9,1,NULL,NULL);
        CREATE TABLE products(id,price_amount numeric,cost_price_amount numeric,wholesale_prices,deleted_at,updated_at);
        INSERT INTO products VALUES(10,5,4.16,'[]',NULL,NULL),(11,9,9,NULL,NULL,NULL);
        """)
        self.now = datetime.now(timezone.utc)
        self.row = dict(currency="CNY", factorE8="670083592", expiresAt=(self.now+timedelta(hours=4)).isoformat(),
                        rounding=dict(digits=2, mode="half-up"))
        self.data = dict(currency="USD", rates=[self.row])

    def test_price_cost_and_public_reference(self):
        fx.sync(self.root, 2, self.data)
        self.assertEqual(self.db.execute("SELECT price_amount,cost_price_amount FROM product_skus ORDER BY id").fetchall(),
                         [(111,105.67),(30,27.88),(9,9)])
        self.assertEqual(self.db.execute("SELECT price_amount,cost_price_amount FROM products ORDER BY id").fetchall(),
                         [(30,27.88),(9,9)])
        self.assertEqual(json.loads(self.target.read_text())["factorE8"], "670083592")
        self.assertEqual(fx.apply(self.db, 2, self.row), (1,2,0))
        self.row["factorE8"] = "700000000"
        fx.sync(self.root, 2, self.data)
        self.assertEqual(self.db.execute("SELECT price_amount FROM product_skus WHERE id=20").fetchone(), (116,))

    def test_invalid_quote_or_binding(self):
        for change in [dict(currency="EUR"),dict(factorE8="0"),dict(factorE8="900000000"),
                       dict(expiresAt=self.now.isoformat()),dict(rounding={})]:
            with self.assertRaises(ValueError):
                fx.sync(self.root, 2, dict(self.data, rates=[self.row | change]))
        with self.assertRaises(ValueError):
            fx.sync(self.root, 1, self.data)
        self.assertFalse(self.target.exists())

    def test_partial_change_rolls_back(self):
        self.db.execute("UPDATE sku_mappings SET upstream_price=0 WHERE local_sku_id=21")
        self.db.commit()
        with self.assertRaises(ValueError):
            fx.sync(self.root, 2, self.data)
        self.assertFalse(self.target.exists())
        self.assertEqual(self.db.execute("SELECT price_amount FROM product_skus WHERE id=20").fetchone(), (17,))
        self.assertEqual(self.db.execute("SELECT exchange_rate FROM site_connections").fetchone(), (6.7,))

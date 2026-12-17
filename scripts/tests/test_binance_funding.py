"""No network or exchange credentials. Test the actual signature transport with fake replies."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from decimal import Decimal
import json
from pathlib import Path
import sqlite3
import sys
import tempfile
import unittest
from unittest.mock import patch
from uuid import uuid4

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import binance_funding as funding
from binance_funding import api

ADDRESS = "0x" + "1" * 40


class FundingTest(unittest.TestCase):
    def test_overview_never_submits(self):
        import io
        from types import SimpleNamespace
        handler = SimpleNamespace(connection=SimpleNamespace(settimeout=lambda _: None),
                                  server=SimpleNamespace(), wfile=io.BytesIO())
        report = dict(spot_free=Decimal("0"), minimum=Decimal("1"), fee=Decimal("0.01"),
                      shortfall=Decimal("5.01"), checked_at="now", checks_failed=["spot_balance"])
        with patch.object(funding, "fund") as send, patch.object(api, "credentials", return_value=()), patch("binance_preflight.inspect", return_value=report) as inspect:
            for _ in range(2):
                handler.rfile = io.BytesIO(b'{"action":"overview"}')
                funding.Handler.handle(handler)
            send.assert_not_called()
            inspect.assert_called_once_with((), "5")
            self.assertEqual(json.loads(handler.wfile.getvalue().splitlines()[0])["shortfall"], "5.01")

    def setUp(self):
        self.tmp = self.enterContext(tempfile.TemporaryDirectory())
        self.file = Path(self.tmp) / "withdrawals.db"
        self.db = sqlite3.connect(self.file)
        self.addCleanup(self.db.close)
        funding.initialize(self.db)
        self.config = argparse.Namespace(wallet=5, connection=1)
        self.req = dict(action="submit", trace=str(uuid4()), id=str(uuid4()), wallet=5, connection=1, minor=700,
                        amount="7.00", address=ADDRESS, network="BEP20", asset="USDT",
                        expires_at=(datetime.now(timezone.utc) + timedelta(minutes=10)).isoformat())
        self.net = dict(network="BSC", contractAddress=funding.USDT, withdrawEnable=True,
                        withdrawTag=False, busy=False, withdrawMin="3", withdrawMax="1000000",
                        withdrawFee="0.01", withdrawIntegerMultiple="0.00000001")
        self.permissions = {k: k in ("ipRestrict", "enableReading", "enableWithdrawals") for k in api.FIELDS}
        self.data = {api.PERMISSIONS: self.permissions, api.TRAVEL: {"questionnaireCountryCode": "NIL"},
                     api.COINS: [dict(coin="USDT", free="15", withdrawAllEnable=True, networkList=[self.net])]}
        self.transport = self.enterContext(patch.object(api.http.client, "HTTPSConnection"))

    def read(self):
        return self.net, Decimal("50")

    def submit(self, **changes):
        return funding.fund(self.db, self.req | changes, self.config, ("demo", "dummy"))

    def history(self, **changes):
        return dict(dict(withdrawOrderId="lc" + self.req["trace"].replace("-", ""), id="wid",
                         coin="USDT", address=ADDRESS, network="BSC", walletType=0, transferType=0,
                         amount="7.00000000", transactionFee="0.0100", status=6, txId="0x" + "a"*64), **changes)

    def test_signed_submit_and_reconcile(self):
        import hmac
        from urllib.parse import parse_qs
        conn = self.transport.return_value
        response = conn.getresponse.return_value
        response.status = 200
        replies = []
        for data in [*self.data.values(), {"id": "wid"}, [self.history()]]:
            replies.extend([b'{"serverTime":123}', json.dumps(data).encode()])
        response.read.side_effect = replies
        with patch.object(funding, "verify") as verify:
            result = self.submit()
            verify.assert_called_once()
            self.assertEqual((result["status"], result["gross"]), ("processing", "7.01"))
            self.assertEqual(self.submit(action="status")["tx_id"], self.history()["txId"])
            self.assertEqual(self.submit()["status"], "completed")
        post, = [call for call in conn.request.call_args_list if call.args[0] == "POST"]
        self.assertEqual(post.args[1], funding.APPLY)
        raw, signature = post.kwargs["body"].split("&signature=")
        self.assertEqual(signature, hmac.digest(b"dummy", raw.encode(), "sha256").hex())
        params = parse_qs(raw)
        for key, value in dict(coin="USDT", network="BSC", address=ADDRESS, amount="7.01",
                               withdrawOrderId=self.history()["withdrawOrderId"], walletType="0").items():
            self.assertEqual(params[key], [value])
        self.assertIn(funding.HISTORY + "?", conn.request.call_args.args[1])

    def test_timeout_restart_never_reposts(self):
        with patch.object(funding, "snapshot", return_value=self.read()), patch.object(funding, "verify"), \
                patch.object(funding, "signed") as signed:
            self.assertEqual(self.submit(action="status")["status"], "unknown")
            signed.assert_not_called()
            signed.side_effect = [TimeoutError(), [], [self.history(address="0x"+"2"*40)],
                                  [self.history(amount="7.01")], [self.history()], [self.history()]]
            self.assertEqual(self.submit()["status"], "unknown")
            self.db.close()
            self.db = sqlite3.connect(self.file)
            self.addCleanup(self.db.close)
            funding.initialize(self.db)
            self.assertEqual(self.submit(amount="2")["reason"], "intent_conflict")
            for _ in range(3):
                self.assertEqual(self.submit()["status"], "unknown")
            self.assertEqual(self.submit()["status"], "completed")
            self.assertEqual([c.args[1] for c in signed.call_args_list], [funding.APPLY] + [funding.HISTORY]*4)

    def test_rejected_and_ambiguous_history(self):
        row = dict(withdrawal_id="wid", fee="0.01")
        ref = self.history()["withdrawOrderId"]
        for data, expected in [([self.history(status=3)], "failed"), ([self.history(status=4)], "processing"),
                               ([self.history(), self.history()], "unknown"), ([self.history(txId="")], "unknown"),
                               ([self.history(transactionFee="0.02")], "unknown"), ([self.history(id="another")], "unknown")]:
            with patch.object(funding, "signed", return_value=data):
                self.assertEqual(funding.reconcile(row, self.req, ("demo", "dummy"), ref)[0], expected)

    def test_parallel_attempts_only_one_post(self):
        def run(_):
            db = sqlite3.connect(self.file)
            try:
                funding.initialize(db)
                return funding.fund(db, self.req, self.config, ("demo","dummy"))
            finally:
                db.close()
        with patch.object(funding, "snapshot", return_value=self.read()), patch.object(funding, "verify"), \
                patch.object(funding, "signed", side_effect=lambda _, path, *args: {"id":"wid"} if path == funding.APPLY else []) as signed:
            with ThreadPoolExecutor(4) as pool:
                list(pool.map(run, range(4)))
            self.assertEqual(sum(c.args[1] == funding.APPLY for c in signed.call_args_list), 1)

    def test_changed_checkout_blocks_before_submission(self):
        self.config.quote_socket = "/unused"
        with patch.object(funding, "snapshot", return_value=self.read()), patch.object(funding.socket, "socket") as sock:
            stream = sock.return_value.__enter__.return_value.makefile.return_value.__enter__.return_value
            stream.readline.return_value = json.dumps(self.req | dict(address="0x"+"2"*40))
            with self.assertRaisesRegex(funding.Blocked, "quote_changed"):
                self.submit()
            self.transport.assert_not_called()

    def test_order_binding_and_exchange_limits(self):
        for reason, change in [
            ("address", dict(address="0x" + "0"*40)), ("network", dict(network="TRC20")),
            ("network", dict(asset="USDC")), ("binding", dict(wallet=6)),
            ("expiry", dict(expires_at=datetime.now(timezone.utc).isoformat())),
            ("invalid_number", dict(amount="0")), ("address", dict(address="0x123")),
            ("precision", dict(amount="7.000000001")), ("invalid_number", dict(amount="7e0")),
        ]:
            with self.subTest(reason=reason), self.assertRaisesRegex(funding.Blocked, reason):
                funding.estimate(self.req | change, self.config, self.read)
        for key, val, reason in [("withdrawMax", "6", "network_limits"), ("withdrawMin", "8", "network_limits"),
                                 ("withdrawIntegerMultiple", "0.1", "precision")]:
            with patch.dict(self.net, {key: val}), self.assertRaisesRegex(funding.Blocked, reason):
                funding.estimate(self.req, self.config, self.read)
        self.assertEqual(self.db.execute("SELECT count(*) FROM withdrawals").fetchone()[0], 0)

    def test_account_checks_fail_closed(self):
        def read(pair=None, timestamp=None, *, endpoint=None):
            return self.data[endpoint] if pair else {"serverTime": 123}

        with patch.object(api, "request", side_effect=read):
            for target, change, reason in [
                (self.permissions, dict(enableWithdrawals=False), "permissions"),
                (self.permissions, dict(ipRestrict=False), "permissions"),
                (self.permissions, dict(permitsUniversalTransfer=True), "permissions"),
                (self.data[api.TRAVEL], dict(questionnaireCountryCode="AE"), "travel_rule"),
                (self.net, dict(busy=True), "network"), (self.net, dict(contractAddress=ADDRESS), "network"),
                (self.data[api.COINS][0], dict(free="7"), "spot_balance"),
            ]:
                with patch.dict(target, change), self.assertRaisesRegex(funding.Blocked, reason):
                    self.submit()

import argparse
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import getcodex_quote_worker as worker


class QuoteTest(unittest.TestCase):
    def setUp(self):
        tmp = self.enterContext(tempfile.TemporaryDirectory())
        self.enterContext(patch.object(worker.probe, "HOME", Path(tmp) / "fresh" / "lexcard"))
        self.enterContext(patch.object(worker.probe, "read_key", return_value="test"))
        self.req = dict(trace=str(uuid.uuid4()), connection=1, wallet=2, minor=612, balance=111)
        self.config = argparse.Namespace(connection=1, wallet=2, max_minor=2000)
        self.row = dict(id="mock", status="PENDING", provider="gmpay", currency="USD",
                        amountMinor="612", expiresAt="2099-01-01T00:00:00Z")
        self.created = []

        def api(key, path, intent=None):
            if path == "/wallet":
                return dict(currency="USD", available="111")
            self.assertEqual(path, "/topups")
            if intent:
                self.created.append(intent["idempotency"])
                self.assertEqual(json.loads(json.dumps(intent["body"])), {"amountMinor": str(self.req["minor"]), "provider": "gmpay"})
                return dict(id="mock", checkoutUrl="https://gmpay.getcodex.plus/test", credited=False)
            return dict(items=[self.row])

        self.enterContext(patch.object(worker.probe, "api", side_effect=api))
        self.checkout = self.enterContext(patch.object(worker.probe, "checkout", return_value=dict(
            amount="6.12", address="0x" + "1" * 40, asset="USDT", network="BEP20")))

    def test_large_wallet_and_session_key(self):
        self.req["wallet"] = self.config.wallet = 1_000_000_000_000_000_001
        self.config.session_key = worker.probe.validate_key("mbk_test\n")
        worker.preview(json.loads(json.dumps(self.req)), self.config)
        worker.probe.read_key.assert_not_called()
        with self.assertRaises(ValueError):
            worker.preview(self.req | dict(wallet=self.req["wallet"] + 1), self.config)

    def test_invalid_gateway_output_does_not_authorize_payment(self):
        for patch_data in [dict(address="0x" + "0"*40), dict(amount="0.000000001"), dict(network="TRC20")]:
            with patch.dict(self.checkout.return_value, patch_data), self.assertRaises(ValueError):
                worker.preview(self.req, self.config)
        self.assertEqual(len(self.created), 1)

    def test_network_selection_in_both_gateway_languages(self):
        english = "Select payment network and asset\nNETWORK\nBSC\nCURRENCY\nUSDT\nContract Address\nConfirm payment"
        chinese = "选择支付网络和币种 网络 BSC 币种 USDT 合约地址 确认支付"
        self.assertEqual(worker.probe.bsc_selector(english), "Confirm payment")
        self.assertEqual(worker.probe.bsc_selector(chinese), "确认支付")
        for other in [english.replace("BSC", "Polygon"), english.replace("USDT","USDC"),
                      "Expired " + english, chinese + " 已取消", english + chinese]:
            self.assertIsNone(worker.probe.bsc_selector(other))

    def test_waiting_screen_with_payment_help_link(self):
        address = "0x" + "1" * 40
        text = ("Amount to pay\n7.37\u00a0USDT\nThe amount received after fees should be 7.37 USDT.\nBSC\n"
                "Order amount 7.37 USD\nPAYMENT ADDRESS\n" + address + "\nPaid but not confirmed?\nWaiting for confirmation")
        self.assertEqual(worker.probe.quote(text), dict(asset="USDT", network="BEP20", amount="7.37", address=address))
        for suffix in ["Paid", "payment successful", "expired", "Cancelled", "Canceled", "7.38 USDT"]:
            self.assertIsNone(worker.probe.quote(text + "\n" + suffix))

    def test_no_default_checkout_cap(self):
        self.config.max_minor = None
        self.req["minor"] = 3000
        self.row["amountMinor"] = "3000"
        self.checkout.return_value["amount"] = "30"
        self.assertEqual(worker.preview(self.req, self.config)["amount"], "30")
        self.assertEqual(len(self.created), 1)

    def test_reuses_original_intent(self):
        for _ in range(2):
            self.assertEqual(worker.preview(self.req, self.config)["amount"], "6.12")
        self.assertEqual(len(self.created), 1)

    def test_mismatched_request_never_creates(self):
        for change in (dict(wallet=3), dict(balance=100), dict(minor=2001), dict(connection=2)):
            with self.assertRaises(ValueError):
                worker.preview(self.req | change, self.config)
        self.assertFalse(self.created)

    def test_another_order_cannot_open_while_pending(self):
        worker.preview(self.req, self.config)
        with self.assertRaises(ValueError):
            worker.preview(self.req | dict(trace=str(uuid.uuid4())), self.config)
        self.assertEqual(len(self.created), 1)

    def test_verify_uses_saved_quote_and_live_status(self):
        quote = worker.preview(self.req, self.config)
        req = self.req | dict(action="verify", id="mock")
        self.assertEqual(worker.preview(req, self.config), quote)
        self.row["status"] = "CREDITED"
        with self.assertRaises(ValueError):
            worker.preview(req, self.config)
        self.assertEqual(len(self.created), 1)
        self.checkout.assert_called_once()

    def test_status_is_read_only_and_requires_original_order(self):
        worker.preview(self.req, self.config)
        req = self.req | dict(action="status", id="mock")
        for status in ("WINDOW_CLOSED", "CREDITED"):
            self.row.update(status=status)
            self.assertEqual(worker.preview(req, self.config), dict(id="mock", status=status))
        self.assertEqual(len(self.created), 1)
        self.checkout.assert_called_once()
        with self.assertRaises(ValueError):
            worker.preview(req | dict(id="other"), self.config)

    def test_status_does_not_open_missing_order(self):
        with self.assertRaises(FileNotFoundError):
            worker.preview(self.req | dict(action="status"), self.config)
        self.assertFalse(self.created)

    def test_expired_order_never_opens(self):
        self.row.update(expiresAt="2000-01-01T00:00:00Z")
        with self.assertRaises(ValueError):
            worker.preview(self.req, self.config)
        self.checkout.assert_not_called()


if __name__ == "__main__":
    unittest.main()

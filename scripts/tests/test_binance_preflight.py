"""Only synthetic balances and HTTP responses are used here."""
import json
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import binance_preflight as check
import binance_permission_probe as api


class ReadOnlyTests(unittest.TestCase):
    def run_check(self, free="7.38", capital=None, fee="0.01", step="0.00000001", target="7.37"):
        net = dict(network="BSC", withdrawEnable=True, busy=False, contractAddress=check.USDT,
                   withdrawFee=fee, withdrawIntegerMultiple=step, withdrawMin="5", withdrawMax="20000000")
        responses = [
            {k: k in ("ipRestrict", "enableReading", "enableWithdrawals") for k in api.FIELDS},
            {"questionnaireCountryCode": "NIL"},
            [dict(coin="USDT", free=capital or free, withdrawAllEnable=True, networkList=[net])],
            dict(accountType="SPOT", canWithdraw=True, balances=[dict(asset="USDT", free=free, locked="20")]),
        ]
        with patch("http.client.HTTPSConnection") as transport:
            conn = transport.return_value
            reply = conn.getresponse.return_value
            reply.status = 200
            reply.read.side_effect = [json.dumps(item).encode() for obj in responses
                                      for item in ({"serverTime": 123}, obj)]
            result = check.inspect(("test-key", "test-secret"), target)
            self.assertEqual([(c.args[0], c.args[1].split("?")[0]) for c in conn.request.call_args_list],
                             [("GET", path) for endpoint in (api.PERMISSIONS, api.TRAVEL, api.COINS, api.SPOT)
                              for path in (api.CLOCK, endpoint)])
            return result

    def test_exact_balance(self):
        result = self.run_check()
        self.assertEqual(result["checks_failed"], [])
        self.assertEqual(str(result["estimated_gross"]), "7.38")
        self.assertFalse(result["checkout_verified"])

    def test_fee_change_and_locked_balance(self):
        result = self.run_check(fee="0.02")
        self.assertEqual(result["checks_failed"], ["spot_balance"])
        self.assertEqual(str(result["shortfall"]), "0.01")
        self.assertEqual(str(self.run_check(free="0")["shortfall"]), "7.38")

    def test_reject_mismatch_under_minimum_or_rounding(self):
        self.assertIn("balance_mismatch", self.run_check(capital="8")["checks_failed"])
        self.assertIn("network_limits", self.run_check(target="4.00")["checks_failed"])
        self.assertIn("precision", self.run_check(step="0.1")["checks_failed"])
        with self.assertRaisesRegex(check.Blocked, "precision"):
            self.run_check(target="7.370000001")

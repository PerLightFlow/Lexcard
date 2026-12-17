"""Offline tests. The transport is mocked even for public requests."""
import hashlib
import hmac
import io
import json
import runpy
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import patch

probe = runpy.run_path(str(Path(__file__).resolve().parents[1] / "binance_permission_probe.py"))
main = probe["main"]
key, secret = "mock-key" * 4, "mock-secret" * 4


class ProbeTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        self.path = root / "credentials"
        self.path.write_text(key + "\n" + secret + "\n")
        self.path.chmod(0o600)
        self.enterContext(patch.dict(main.__globals__, DIRECTORY=root, CREDENTIALS=self.path))
        self.enterContext(patch("sys.argv", ["probe.py"]))
        self.transport = self.enterContext(patch("http.client.HTTPSConnection"))
        self.conn = self.transport.return_value
        self.response = self.conn.getresponse.return_value
        self.response.status = 200
        self.output = self.enterContext(redirect_stdout(io.StringIO()))
        self.enterContext(patch("os.umask"))

    def test_only_two_gets(self):
        self.response.read.side_effect = [b'{"serverTime":123}', json.dumps({
            "enableReading": True, "enableSpotAndMarginTrading": False,
            "permitsUniversalTransfer": False, "enableWithdrawals": True,
            "unexpected": secret,
        }).encode()]
        main()
        self.assertEqual(self.transport.call_count, 2)
        for call in self.transport.call_args_list:
            self.assertEqual(call.args[0], "api.binance.com")
        query = "timestamp=123&recvWindow=5000"
        digest = hmac.new(secret.encode(), query.encode(), hashlib.sha256).hexdigest()
        self.assertEqual(self.conn.request.call_count, 2)
        first, second = self.conn.request.call_args_list
        self.assertEqual(first.args, ("GET", "/api/v3/time"))
        self.assertEqual(first.kwargs["headers"], {})
        self.assertEqual(second.args, ("GET", "/sapi/v1/account/apiRestrictions?" + query + "&signature=" + digest))
        self.assertEqual(second.kwargs["headers"], {"X-MBX-APIKEY": key})
        for value in (key, secret, digest):
            self.assertNotIn(value, self.output.getvalue())
        self.assertIn("enableFutures 未知", self.output.getvalue())

    def test_redirect_is_not_followed(self):
        self.response.status = 302
        self.response.read.return_value = secret.encode()
        with self.assertRaises(probe["CheckError"]) as err:
            probe["request"]((key, secret), 123)
        self.assertNotIn(secret, str(err.exception))
        self.assertEqual(self.conn.request.call_count, 1)

    def test_public_does_not_read_credentials(self):
        self.path.unlink()
        self.response.read.return_value = b'{"serverTime":123}'
        with patch("sys.argv", ["probe.py", "--public"]):
            main()
        self.conn.request.assert_called_once_with("GET", "/api/v3/time", headers={})

    def test_insecure_file_blocks_network(self):
        self.path.chmod(0o644)
        with self.assertRaises(probe["CheckError"]):
            main()
        self.transport.assert_not_called()


if __name__ == "__main__":
    unittest.main()

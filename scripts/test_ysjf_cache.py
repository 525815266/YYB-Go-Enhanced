import contextlib
from datetime import datetime, timedelta
import importlib.util
import io
import os
from pathlib import Path
import unittest
from unittest.mock import patch


path = Path(__file__).with_name("影视飓风_code版.py")
spec = importlib.util.spec_from_file_location("ysjf", path)
ysjf = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ysjf)


class TokenCacheTests(unittest.TestCase):
    def test_numeric_ref_cannot_reuse_old_business_session(self):
        server = "http://example.invalid@1"
        ysjf.SESSION_ID, ysjf.COOKIE_HEADER = "old-session", "old-cookie"

        def request_code(ref):
            self.assertEqual(ref, server)
            self.assertEqual((ysjf.SESSION_ID, ysjf.COOKIE_HEADER), ("", ""))
            return "synthetic-code"

        with patch.object(ysjf, "load_token_cache") as load, \
             patch.object(ysjf, "save_token_cache") as save, \
             patch.object(ysjf, "api_get") as verify, \
             patch.object(ysjf, "get_code", side_effect=request_code), \
             patch.object(ysjf, "login_by_code", return_value=("new-token", {})):
            self.assertEqual(ysjf.login_with_cache(server, None), ("new-token", {}))
        load.assert_not_called()
        save.assert_not_called()
        verify.assert_not_called()

    def test_openid_cache_is_separate_from_legacy_keys_and_other_accounts(self):
        first = "http://example.invalid@synthetic-first"
        second = "http://example.invalid@synthetic-second"
        expiry = (datetime.now() + timedelta(hours=2)).isoformat()
        cache = {first: {"token": "legacy", "expireTime": expiry}}
        with patch.object(ysjf, "load_token_cache", return_value=cache), \
             patch.object(ysjf, "save_token_cache"), contextlib.redirect_stdout(io.StringIO()):
            self.assertIsNone(ysjf.get_cached_token(first))
            ysjf.set_cached_token(first, "first-token", expiry, {"cookie": "first-cookie"})
            ysjf.set_cached_token(second, "second-token", expiry)
            self.assertEqual(ysjf.get_cached_token(first), "first-token")
            self.assertEqual(ysjf.get_cached_token(second), "second-token")
            self.assertEqual(ysjf.get_cached_extra(first)["cookie"], "first-cookie")
            self.assertEqual(ysjf.get_cached_extra(second)["cookie"], "")

    def test_empty_managed_account_list_does_not_use_default_code_server(self):
        with patch.dict(os.environ, {"YYB_SERVER": "\n", "CODE_SERVER": "127.0.0.1:8088"}):
            module = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(module)
        with patch.object(module, "run_account") as run, contextlib.redirect_stdout(io.StringIO()):
            module.main()
        run.assert_not_called()


if __name__ == "__main__":
    unittest.main()

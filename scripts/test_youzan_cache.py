import contextlib
import importlib.util
import io
from pathlib import Path
import unittest
from unittest.mock import patch


def load_script(filename):
    spec = importlib.util.spec_from_file_location("youzan", Path(__file__).with_name(filename))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class YouzanCacheTests(unittest.TestCase):
    store = {"appId": "wx1234567890abcdef", "kdtId": "1", "checkinId": "2"}
    scripts = ("有赞_code版.py", "有赞通用_code版.py")

    def test_numeric_account_does_not_read_write_or_delete_business_cache(self):
        for filename in self.scripts:
            with self.subTest(script=filename):
                script = load_script(filename)
                server = "http://example.invalid@1"
                cred = {"accessToken": "fresh"}
                with contextlib.redirect_stdout(io.StringIO()), \
                     patch.object(script, "load_token_cache") as read, \
                     patch.object(script, "save_token_cache") as write, \
                     patch.object(script, "check_session") as verify, \
                     patch.object(script, "get_code", return_value="test-code") as get_code, \
                     patch.object(script, "login_by_code", return_value=(cred, {})), \
                     patch.object(script, "build_h5_url"), \
                     patch.object(script, "api_get", return_value={"code": 1, "msg": "token expired"}):
                    self.assertEqual(script.login_with_cache(server, self.store, None), (cred, {}))
                    script.do_sign(server, self.store, cred, None)
                get_code.assert_called_once_with(server, self.store["appId"])
                read.assert_not_called()
                write.assert_not_called()
                verify.assert_not_called()

    def test_openid_account_reuses_verified_cache(self):
        for filename in self.scripts:
            with self.subTest(script=filename):
                script = load_script(filename)
                server = "http://example.invalid@synthetic-openid"
                cred = {"accessToken": "cached"}
                with contextlib.redirect_stdout(io.StringIO()), \
                     patch.object(script, "get_cached_token", return_value=cred) as read, \
                     patch.object(script, "check_session", return_value=True) as verify, \
                     patch.object(script, "get_code") as get_code:
                    self.assertEqual(script.login_with_cache(server, self.store, None), (cred, None))
                expected = f"{server}#{self.store['appId']}#{self.store['kdtId']}"
                if filename == self.scripts[1]:
                    expected += f"#{self.store['checkinId']}"
                read.assert_called_once_with(expected)
                verify.assert_called_once()
                get_code.assert_not_called()


if __name__ == "__main__":
    unittest.main()

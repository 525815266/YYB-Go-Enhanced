import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import unittest
from unittest.mock import Mock, patch

import yyb_account_guard


SERVER = "example.test:8000@1"
spec = importlib.util.spec_from_file_location("cpic", Path(__file__).with_name("太平洋碳普惠.py"))
cpic = importlib.util.module_from_spec(spec)
with patch.dict(os.environ, {"YYB_SERVER": SERVER}), \
        patch.object(yyb_account_guard, "filter_accounts", return_value=[SERVER]), \
        contextlib.redirect_stdout(io.StringIO()):
    spec.loader.exec_module(cpic)


class LoginTests(unittest.TestCase):
    @patch.object(cpic, "task_sign")
    @patch.object(cpic, "set_cached_token")
    @patch.object(cpic, "sm2_decrypt")
    @patch.object(cpic, "request_with_proxy")
    @patch.object(cpic, "get_code", return_value="private-code")
    @patch.object(cpic, "get_cached_token", return_value=None)
    @patch.object(cpic, "get_valid_proxy", return_value=(None, None))
    @patch.object(cpic, "check_gmssl", return_value=True)
    @patch.object(cpic, "sleep")
    def test_missing_key_stops_before_decryption_or_sign_in(
        self, _sleep, _gmssl, _proxy, _cache, get_code, request, decrypt, save_cache, sign
    ):
        request.return_value.json.return_value = {
            "code": 200, "mobile": "private-mobile", "data": {"response": "private-ciphertext"},
        }
        with contextlib.redirect_stdout(io.StringIO()) as output:
            result = cpic.run_account(1, 1, SERVER)
        self.assertFalse(result["success"])
        self.assertIn("rearEndUse", result["error"])
        self.assertIn("业务码 200", result["error"])
        get_code.assert_called_once()
        request.assert_called_once()
        decrypt.assert_not_called()
        save_cache.assert_not_called()
        sign.assert_not_called()
        visible = output.getvalue() + cpic.build_notify([result])
        for value in ("private-mobile", "private-ciphertext", "private-code"):
            self.assertNotIn(value, visible)

    def test_malformed_responses_are_not_logged_or_returned(self):
        for plain, expected in [
            ("private-non-json", "不是 JSON"),
            (json.dumps(["private-login-detail"]), "格式异常"),
            (json.dumps({"other": "private-login-detail"}), "token"),
        ]:
            with self.subTest(expected=expected):
                response = Mock()
                response.json.return_value = {
                    "code": 200, "data": {"rearEndUse": "private-key", "response": "private-ciphertext"},
                }
                with patch.object(cpic, "request_with_proxy", return_value=response), \
                        patch.object(cpic, "sm2_decrypt", return_value=plain), \
                        contextlib.redirect_stdout(io.StringIO()) as output:
                    account, outcome = cpic.login_by_code(SERVER, "private-code", None)
                self.assertIsNone(account)
                self.assertIn(expected, outcome["error"])
                self.assertNotIn("private-", output.getvalue() + str(outcome))

    def test_complete_login_still_saves_the_account(self):
        response = Mock()
        response.json.return_value = {
            "code": 200, "data": {"rearEndUse": "test-key", "response": "test-ciphertext"},
        }
        with patch.object(cpic, "get_cached_token", return_value=None), \
                patch.object(cpic, "get_code", return_value="test-code"), \
                patch.object(cpic, "request_with_proxy", return_value=response), \
                patch.object(cpic, "sm2_decrypt", return_value=json.dumps({"token": "test-token"})), \
                patch.object(cpic, "set_cached_token") as save, \
                contextlib.redirect_stdout(io.StringIO()) as output:
            account, outcome = cpic.login_with_cache(SERVER, None)
        self.assertEqual(account.token, "test-token")
        self.assertEqual(outcome, {})
        save.assert_called_once()
        self.assertIs(save.call_args.args[1], account)
        self.assertNotIn("test-token", output.getvalue())

import importlib.util
import os
from pathlib import Path
import unittest
from unittest.mock import Mock, patch


path = Path(__file__).parents[1] / "scripts" / "幸运星.py"
spec = importlib.util.spec_from_file_location("luckystar_script", path)
luckystar = importlib.util.module_from_spec(spec)
spec.loader.exec_module(luckystar)


class LuckyStarYybTests(unittest.TestCase):
    def test_entries_from_env_skip_invalid_and_normalize_scheme(self):
        raw = "\n".join([
            "127.0.0.1:8000@1",
            "http://example.test:9000@2",
            "[object Object]",
            "bad-line",
            "@3",
            "4@",
            "127.0.0.1:8000@1",
        ])
        with patch.dict(os.environ, {"YYB_SERVER": raw}, clear=False):
            entries = luckystar._yyb_entries()
        self.assertEqual(entries, [
            ("http://127.0.0.1:8000", "1"),
            ("http://example.test:9000", "2"),
        ])

    def test_get_code_posts_ref_appid_and_optional_bearer(self):
        reply = Mock(status_code=200)
        reply.json.return_value = {"code": 0, "data": {"result": {"code": "synthetic-code"}}}
        session = Mock()
        session.post.return_value = reply
        with patch.dict(os.environ, {"YYB_API_KEY": "synthetic-token"}, clear=False), \
                patch.object(luckystar.requests, "Session", return_value=session):
            code = luckystar._yyb_get_wx_code("http://127.0.0.1:8000", "7", luckystar.ELE_APPID)
        self.assertEqual(code, "synthetic-code")
        self.assertFalse(session.trust_env)
        args, kwargs = session.post.call_args
        self.assertEqual(args, ("http://127.0.0.1:8000/wxapp/getCode",))
        self.assertEqual(kwargs["json"], {"ref": "7", "app_id": luckystar.ELE_APPID})
        self.assertEqual(kwargs["headers"]["Authorization"], "Bearer synthetic-token")
        self.assertEqual(kwargs["timeout"], 30)

    def test_get_code_rejects_errors_instead_of_returning_them_as_code(self):
        for status, body in (
            (502, {}),
            (200, {"code": 500, "message": "synthetic-failure"}),
            (200, {"code": 0, "data": {"result": {}}}),
            (200, {"code": 0, "data": {"code": "invalid"}}),
        ):
            with self.subTest(status=status, body=body):
                reply = Mock(status_code=status)
                reply.json.return_value = body
                session = Mock()
                session.post.return_value = reply
                env = {"YYB_API_KEY": ""}
                with patch.dict(os.environ, env, clear=False), \
                        patch.object(luckystar.requests, "Session", return_value=session):
                    with self.assertRaises(RuntimeError):
                        luckystar._yyb_get_wx_code("http://127.0.0.1:8000", "7", luckystar.ELE_APPID)
                self.assertNotIn("Authorization", session.post.call_args.kwargs["headers"])

    def test_yyb_mode_exchanges_code_for_cookie_and_uses_cache_on_failure(self):
        env = {"YYB_SERVER": "127.0.0.1:8000@1\n127.0.0.1:8000@2", "ELM_ONLY_REFS": ""}
        with patch.dict(os.environ, env, clear=False), \
                patch.object(luckystar, "_yyb_get_wx_code", side_effect=["code-1", RuntimeError("取码失败")]), \
                patch.object(luckystar, "_elm_login_by_wxcode", return_value=({"SID": "synthetic"}, "uid")) as login, \
                patch.object(luckystar, "_elm_cookies_to_string", return_value="SID=synthetic; cookie2=value"), \
                patch.object(luckystar, "_elm_load_cache", return_value={"账号2": "SID=cached; cookie2=value"}), \
                patch.object(luckystar, "_elm_save_cache") as save, \
                patch.object(luckystar.time, "sleep"):
            accounts = luckystar._load_accounts_from_yyb()
        self.assertEqual(accounts, [
            ("账号1", "SID=synthetic; cookie2=value"),
            ("账号2", "SID=cached; cookie2=value"),
        ])
        login.assert_called_once_with("code-1")
        save.assert_called_once_with("账号1", "SID=synthetic; cookie2=value")

    def test_only_refs_filters_before_requesting_codes(self):
        env = {"YYB_SERVER": "127.0.0.1:8000@1\n127.0.0.1:8000@2", "ELM_ONLY_REFS": "2"}
        with patch.dict(os.environ, env, clear=False), \
                patch.object(luckystar, "_yyb_get_wx_code", return_value="code-2") as get_code, \
                patch.object(luckystar, "_elm_login_by_wxcode", return_value=({"SID": "s"}, "uid")), \
                patch.object(luckystar, "_elm_cookies_to_string", return_value="SID=s; cookie2=c"), \
                patch.object(luckystar, "_elm_load_cache", return_value={}), \
                patch.object(luckystar, "_elm_save_cache"), \
                patch.object(luckystar.time, "sleep"):
            accounts = luckystar._load_accounts_from_yyb()
        self.assertEqual([rmk for rmk, _ in accounts], ["账号2"])
        get_code.assert_called_once_with("http://127.0.0.1:8000", "2", luckystar.ELE_APPID)


if __name__ == "__main__":
    unittest.main()

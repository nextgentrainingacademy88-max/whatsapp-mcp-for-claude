"""Tests for whatsapp.py: recipients, the bridge token, missing database and the send helpers."""

from __future__ import annotations

import os
import sqlite3
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(HERE))

import whatsapp as wa  # noqa: E402


class TestRecipient(unittest.TestCase):
    def test_normalise(self) -> None:
        self.assertEqual(wa._normalise_recipient("+1 555-123-4567"), "15551234567")
        self.assertEqual(wa._normalise_recipient(" (555) 123.4567 "), "5551234567")
        self.assertEqual(wa._normalise_recipient("15551234567@s.whatsapp.net"), "15551234567@s.whatsapp.net")
        self.assertEqual(wa._normalise_recipient("120363000000@g.us"), "120363000000@g.us")

    def test_check(self) -> None:
        self.assertIsNone(wa._check_recipient("15551234567"))
        self.assertIsNone(wa._check_recipient("120363000000@g.us"))
        self.assertIsNotNone(wa._check_recipient(""))
        self.assertIsNotNone(wa._check_recipient("not a number"))

    def test_send_message_posts_the_normalised_number(self) -> None:
        with mock.patch.object(wa, "_post_send", return_value=(True, "ok")) as post:
            self.assertEqual(wa.send_message("+1 555 123 4567", "hi"), (True, "ok"))
        self.assertEqual(post.call_args.args[0], {"recipient": "15551234567", "message": "hi"})

    def test_bad_recipient_never_reaches_the_bridge(self) -> None:
        with mock.patch.object(wa, "_post_send") as post:
            ok, message = wa.send_message("hello", "hi")
        self.assertFalse(ok)
        post.assert_not_called()


class TestBridgeToken(unittest.TestCase):
    def test_env_wins_then_file(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            (Path(d) / "bridge-token").write_text("from-file\n", encoding="utf-8")
            with mock.patch.object(wa, "STORE_DIR", d):
                with mock.patch.dict(os.environ, {"WA_BRIDGE_TOKEN": "from-env"}):
                    self.assertEqual(wa._bridge_headers(), {"X-Bridge-Token": "from-env"})
                with mock.patch.dict(os.environ, {}, clear=False):
                    os.environ.pop("WA_BRIDGE_TOKEN", None)
                    self.assertEqual(wa._bridge_headers(), {"X-Bridge-Token": "from-file"})

    def test_no_token_anywhere(self) -> None:
        with tempfile.TemporaryDirectory() as d, mock.patch.object(wa, "STORE_DIR", d):
            os.environ.pop("WA_BRIDGE_TOKEN", None)
            self.assertEqual(wa._bridge_headers(), {})

    def test_default_url_avoids_localhost(self) -> None:
        self.assertNotIn("localhost", wa.WHATSAPP_API_BASE_URL)


class TestDatabase(unittest.TestCase):
    def test_missing_database_is_an_error_not_an_empty_list(self) -> None:
        with tempfile.TemporaryDirectory() as d, mock.patch.object(wa, "MESSAGES_DB_PATH", str(Path(d) / "nope.db")):
            for call in (lambda: wa.list_chats(), lambda: wa.list_messages(), lambda: wa.search_contacts("a"),
                         lambda: wa.get_last_interaction("1@s.whatsapp.net"), lambda: wa.get_chat("x"),
                         lambda: wa.get_contact_chats("x"), lambda: wa.get_direct_chat_by_contact("1")):
                with self.assertRaises(wa.DatabaseNotFound) as ctx:
                    call()
                self.assertIn("message database not found", str(ctx.exception))

    def test_last_interaction_returns_text_when_nothing_found(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            db = Path(d) / "messages.db"
            con = sqlite3.connect(db)
            con.executescript("""
                CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
                CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
                    is_from_me BOOLEAN, media_type TEXT, filename TEXT, PRIMARY KEY (id, chat_jid));""")
            con.commit()
            con.close()
            with mock.patch.object(wa, "MESSAGES_DB_PATH", str(db)):
                result = wa.get_last_interaction("15551234567@s.whatsapp.net")
        self.assertIsInstance(result, str)
        self.assertIn("No messages", result)


class TestSendFiles(unittest.TestCase):
    def test_relative_path_is_refused_before_any_request(self) -> None:
        with mock.patch.object(wa, "_post_send") as post:
            ok, message = wa.send_file("15551234567", "store/whatsapp.db")
        self.assertFalse(ok)
        self.assertIn("absolute", message)
        post.assert_not_called()

    def test_converted_temp_ogg_is_deleted_after_sending(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            source = Path(d) / "voice.mp3"
            source.write_bytes(b"x")
            converted = Path(d) / "converted.ogg"
            converted.write_bytes(b"x")
            with mock.patch.object(wa.audio, "convert_to_opus_ogg_temp", return_value=str(converted)), \
                 mock.patch.object(wa, "_post_send", return_value=(True, "sent")) as post:
                self.assertEqual(wa.send_audio_message("15551234567", str(source)), (True, "sent"))
            self.assertEqual(post.call_args.args[0]["media_path"], str(converted))
            self.assertFalse(converted.exists())
            self.assertTrue(source.exists())

    def test_temp_ogg_is_deleted_even_when_sending_fails(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            source = Path(d) / "voice.mp3"
            source.write_bytes(b"x")
            converted = Path(d) / "converted.ogg"
            converted.write_bytes(b"x")
            with mock.patch.object(wa.audio, "convert_to_opus_ogg_temp", return_value=str(converted)), \
                 mock.patch.object(wa, "_post_send", side_effect=RuntimeError("boom")):
                with self.assertRaises(RuntimeError):
                    wa.send_audio_message("15551234567", str(source))
            self.assertFalse(converted.exists())

    def test_ogg_input_is_not_deleted(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            ogg = Path(d) / "voice.ogg"
            ogg.write_bytes(b"x")
            with mock.patch.object(wa, "_post_send", return_value=(True, "sent")):
                wa.send_audio_message("15551234567", str(ogg))
            self.assertTrue(ogg.exists())


class TestPostSend(unittest.TestCase):
    def _response(self, status: int, body: str, json_body=None):
        r = mock.Mock()
        r.status_code, r.text = status, body
        if json_body is None:
            r.json.side_effect = ValueError("no json")
        else:
            r.json.return_value = json_body
        return r

    def test_sends_json_with_token_header(self) -> None:
        with mock.patch.object(wa.requests, "post", return_value=self._response(200, "", {"success": True, "message": "Sent"})) as post, \
             mock.patch.object(wa, "_bridge_headers", return_value={"X-Bridge-Token": "t"}):
            self.assertEqual(wa._post_send({"recipient": "1", "message": "x"}), (True, "Sent"))
        self.assertEqual(post.call_args.kwargs["json"], {"recipient": "1", "message": "x"})
        self.assertEqual(post.call_args.kwargs["headers"], {"X-Bridge-Token": "t"})

    def test_bridge_refusal_message_is_passed_on(self) -> None:
        resp = self._response(400, "", {"success": False, "message": "media_path must be an absolute path"})
        with mock.patch.object(wa.requests, "post", return_value=resp):
            self.assertEqual(wa._post_send({}), (False, "media_path must be an absolute path"))

    def test_plain_text_error_is_reported(self) -> None:
        with mock.patch.object(wa.requests, "post", return_value=self._response(401, "Unauthorized")):
            ok, message = wa._post_send({})
        self.assertFalse(ok)
        self.assertIn("401", message)


if __name__ == "__main__":
    unittest.main()

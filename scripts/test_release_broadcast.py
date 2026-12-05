#!/usr/bin/env python3

from __future__ import annotations

import ast
import hashlib
import importlib.util
import inspect
import json
import sys
import textwrap
import tempfile
import unittest
from html.parser import HTMLParser
from pathlib import Path
from unittest.mock import patch


REPO_ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPO_ROOT / "scripts"))


def load_script(name: str, filename: str):
    path = REPO_ROOT / "scripts" / filename
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"cannot load {path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


class ReleaseCardRendererSafetyTests(unittest.TestCase):
    def test_combined_card_uses_compact_layout_for_five_items(self) -> None:
        module = load_script("x_release_card_compact_test", "x-release-card.py")
        item = module.ChangeItem("core", "Title", "Body", "cyan")
        data = module.CardData(
            core_latest="v0.1.60",
            core_range="v0.1.60",
            core_range_hint="0.1.60",
            luci_latest="v0.1.0-52",
            luci_range="v0.1.0-52",
            luci_range_hint="latest",
            summary="Summary",
            core_items=[item, item],
            luci_items=[item, item, item],
        )

        self.assertIn('<article class="card compact">', module.render_html(data))

    def test_card_can_select_one_release_channel(self) -> None:
        module = load_script("x_release_card_channel_test", "x-release-card.py")
        changelog = """# 更新日誌

| 渠道 | 最新版本 | 發佈時間 |
| --- | --- | --- |
| localClash Core | [v0.1.49](https://example.com/core) | today |
| localclash-luci | [v0.1.0-43](https://example.com/luci) | today |

## 2026-08-09

### localClash Core v0.1.49

Changes:

- Core change，core body。

### localclash-luci v0.1.0-43

Changes:

- LuCI change，luci body。
"""
        core = module.build_card_data(changelog, channel_filter="core")
        self.assertEqual(len(core.core_items), 1)
        self.assertEqual(core.luci_items, [])
        self.assertIn("Core change", core.summary)
        self.assertNotIn("LuCI change", core.summary)

    def test_card_preserves_withdrawals_and_partial_delivery(self) -> None:
        module = load_script("x_release_card_withdrawal_test", "x-release-card.py")

        class VisibleText(HTMLParser):
            def __init__(self):
                super().__init__()
                self.parts = []

            def handle_data(self, data):
                self.parts.append(data)

        cases = (
            ("localclash-luci v0.3", "移除一鍵更新：維持手動更新入口。",
             ("移除一鍵更新", "維持手動更新入口"), ("一鍵更新鏈路", "串起 LuCI")),
            ("localClash Core v0.2", "移除 proxy URI 與 display_name 實驗，保留既有訂閱流程。",
             ("移除 proxy URI 與 display_name 實驗", "保留既有訂閱流程"), ("新增 proxy URI", "來源命名更清楚")),
            ("localclash-luci v0.3", "一鍵更新：僅保留版本檢查，取消自動套用。",
             ("僅保留版本檢查", "取消自動套用"), ("一鍵更新鏈路", "接管恢復")),
            ("localClash Core v0.2", "本次整合撤回測試中的預選機制，維持既有選路。",
             ("撤回測試中的預選機制", "維持既有選路"), ()),
        )
        for heading, change, expected, absent in cases:
            with self.subTest(change=change):
                notes = f"""| localClash Core | v0.2 |
| localclash-luci | v0.3 |

## 2026-12-05

### {heading}
Changes:
- {change}
"""
                parser = VisibleText()
                parser.feed(module.render_html(module.build_card_data(notes)))
                rendered = "".join(parser.parts)
                for text in expected:
                    self.assertTrue(text in rendered, f"Card lost reviewed wording: {text}")
                for text in absent:
                    self.assertFalse(text in rendered, f"Card invented a withdrawn capability: {text}")

    def test_arc_renderer_reuses_existing_context(self) -> None:
        module = load_script("x_release_card_test", "x-release-card.py")
        source = textwrap.dedent(inspect.getsource(module.render_png))
        tree = ast.parse(source)
        forbidden: list[str] = []
        for node in ast.walk(tree):
            if not isinstance(node, ast.Call) or not isinstance(node.func, ast.Attribute):
                continue
            receiver = node.func.value
            if not isinstance(receiver, ast.Name) or receiver.id != "browser":
                continue
            if node.func.attr in {"new_context", "close"}:
                forbidden.append(f"browser.{node.func.attr}()")

        self.assertEqual(forbidden, [])
        reuses_existing_context = any(
            isinstance(node, ast.Assign)
            and any(isinstance(target, ast.Name) and target.id == "context" for target in node.targets)
            and isinstance(node.value, ast.Subscript)
            and isinstance(node.value.value, ast.Name)
            and node.value.value.id == "contexts_before"
            for node in ast.walk(tree)
        )
        self.assertTrue(reuses_existing_context)
        closes_page_in_finally = any(
            isinstance(statement, ast.Expr)
            and isinstance(statement.value, ast.Call)
            and isinstance(statement.value.func, ast.Attribute)
            and isinstance(statement.value.func.value, ast.Name)
            and statement.value.func.value.id == "page"
            and statement.value.func.attr == "close"
            for node in ast.walk(tree)
            if isinstance(node, ast.Try)
            for statement in node.finalbody
        )
        self.assertTrue(closes_page_in_finally)


class ReleaseVersionMigrationTests(unittest.TestCase):
    def setUp(self) -> None:
        self.module = load_script(f"telegram_version_test_{id(self)}", "telegram-channel-update.py")

    def test_core_migration_preserves_history_and_cursor_order(self) -> None:
        tags = self.module.tags_from_title("localClash Core v0.1.104 到 v0.105", "core")
        self.assertEqual(tags, ["v0.1.104", "v0.105"])
        self.assertEqual(self.module.latest_tag(tags), "v0.105")
        self.assertTrue(self.module.should_announce(tags, "v0.1.104"))
        self.assertFalse(self.module.should_announce(tags, "v0.105"))
        self.assertTrue(self.module.should_announce(["v0.106"], "v0.105"))

    def test_luci_migration_preserves_history_and_cursor_order(self) -> None:
        tags = self.module.tags_from_title("localclash-luci v0.1.0-87 到 v0.88", "luci")
        self.assertEqual(tags, ["v0.1.0-87", "v0.88"])
        self.assertEqual(self.module.latest_tag(tags), "v0.88")
        self.assertTrue(self.module.should_announce(tags, "v0.1.0-87"))
        self.assertFalse(self.module.should_announce(tags, "v0.88"))
        self.assertTrue(self.module.should_announce(["v0.89"], "v0.88"))


class SmartReleaseBroadcastTests(unittest.TestCase):
    def setUp(self) -> None:
        self.telegram = load_script(f"telegram_smart_test_{id(self)}", "telegram-channel-update.py")
        self.card = load_script(f"card_smart_test_{id(self)}", "x-release-card.py")
        self.shared = load_script(f"shared_smart_test_{id(self)}", "release_broadcast.py")
        self.smart = {
            "tag": "smart-test-delivery", "maintenance_commit": "a" * 40,
            "upstream_commit": "b" * 40, "manifest_sha256": "c" * 64,
            "release_sha256": "d" * 64,
        }
        self.url = self.shared.smart_release_url(self.smart)
        self.notes = f"""## 2026-12-05

### Mihomo Smart {self.smart['tag']}

Changes:
- UDP 觀測：保留既有選路語意。

Release:
[Smart]({self.url})
"""
        self.state = {"schema_version": 1, "telegram": {"last_announced": {"core": "v0.2", "luci": "v0.3"}}}

    def test_published_manifest_keeps_full_commits_and_exact_file_hash(self) -> None:
        release = {key: value for key, value in self.smart.items() if key != "release_sha256"}
        release.update(schema_version=1, repository="qoli/mihomo-smart-maintenance",
                       identity={key: self.smart[key] for key in ("upstream_commit", "manifest_sha256")})
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "release.json"
            path.write_text(json.dumps(release), encoding="utf-8")
            loaded = self.shared.load_smart_release(path)
            self.assertEqual(loaded["maintenance_commit"], self.smart["maintenance_commit"])
            self.assertEqual(loaded["release_sha256"], hashlib.sha256(path.read_bytes()).hexdigest())
            for field, bad in (("maintenance_commit", "a" * 12), ("repository", "qoli/mihomo-Alpha")):
                with self.subTest(field=field):
                    path.write_text(json.dumps(release | {field: bad}), encoding="utf-8")
                    with self.assertRaises(self.shared.ScriptError):
                        self.shared.load_smart_release(path)
            release["identity"]["upstream_commit"] = "e" * 40
            path.write_text(json.dumps(release), encoding="utf-8")
            with self.assertRaisesRegex(self.shared.ScriptError, "disagrees"):
                self.shared.load_smart_release(path)

    def test_smart_only_card_and_telegram_preserve_source_identity(self) -> None:
        _, body, updated = self.telegram.build_telegram_changelog(self.notes, self.state, self.smart)
        self.assertIn(self.smart["maintenance_commit"], body)
        self.assertIn(self.smart["upstream_commit"], body)
        self.assertEqual(updated["telegram"]["last_announced"]["smart"], self.smart)
        self.assertNotIn("smart", self.state["telegram"]["last_announced"])
        data = self.card.build_card_data(self.notes, channel_filter="smart", smart_release=self.smart)
        rendered = self.card.render_html(data)
        self.assertEqual(len(data.smart_items), 1)
        self.assertEqual(data.core_items + data.luci_items, [])
        self.assertIn(self.smart["tag"], rendered)
        self.assertIn(self.smart["maintenance_commit"][:12], rendered)
        self.assertIn(self.smart["upstream_commit"][:12], rendered)

    def test_same_upstream_new_maintenance_commit_is_eligible(self) -> None:
        self.state["telegram"]["last_announced"]["smart"] = self.smart | {"maintenance_commit": "f" * 40}
        _, _, updated = self.telegram.build_telegram_changelog(self.notes, self.state, self.smart)
        self.assertEqual(updated["telegram"]["last_announced"]["smart"], self.smart)
        with self.assertRaisesRegex(self.telegram.ScriptError, "No unannounced"):
            self.telegram.build_telegram_changelog(self.notes, updated, self.smart)

    def test_smart_update_is_independent_of_unchanged_core_and_luci(self) -> None:
        combined = "| localClash Core | v0.2 |\n| localclash-luci | v0.3 |\n\n" + self.notes + """
### localClash Core v0.2
Changes:
- Core 變更，Core 內容。

### localclash-luci v0.3
Changes:
- LuCI 變更，LuCI 內容。
"""
        _, body, updated = self.telegram.build_telegram_changelog(combined, self.state, self.smart)
        self.assertNotIn("Core 變更", body)
        self.assertNotIn("LuCI 變更", body)
        self.assertEqual(updated["telegram"]["last_announced"]["core"], "v0.2")
        data = self.card.build_card_data(combined, smart_release=self.smart)
        self.assertEqual((len(data.core_items), len(data.luci_items), len(data.smart_items)), (1, 1, 1))
        core_only = self.card.build_card_data(combined, channel_filter="core")
        self.assertEqual(len(core_only.core_items), 1)
        self.assertEqual(core_only.smart_items, [])

    def test_historical_smart_blocks_do_not_reannounce(self) -> None:
        older = self.notes.replace("2026-12-05", "2026-12-04").replace(self.smart["tag"], "older-delivery")
        _, body, updated = self.telegram.build_telegram_changelog(self.notes + "\n" + older, self.state, self.smart)
        self.assertNotIn("older-delivery", body)
        with self.assertRaisesRegex(self.telegram.ScriptError, "No unannounced"):
            self.telegram.build_telegram_changelog(self.notes + "\n" + older, updated, self.smart)

    def test_smart_blocks_require_matching_published_metadata(self) -> None:
        for module, build in ((self.telegram, self.telegram.build_telegram_changelog), (self.card, self.card.build_card_data)):
            for smart, notes in ((None, self.notes), (self.smart, self.notes.replace(self.url, "https://example.test/wrong"))):
                with self.subTest(module=module.__name__, smart=smart), self.assertRaises(module.ScriptError):
                    if module is self.telegram:
                        build(notes, self.state, smart)
                    else:
                        build(notes, smart_release=smart)

    def test_telegram_advances_commit_only_after_successful_send(self) -> None:
        module = self.telegram
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            state = root / "state.json"
            state.write_text(json.dumps(self.state), encoding="utf-8")
            notes, top, image = root / "notes.md", root / "top.md", root / "card.png"
            notes.write_text(self.notes, encoding="utf-8")
            top.write_text("更新公告", encoding="utf-8")
            image.write_bytes(b"image")
            original = state.read_bytes()
            args = module.argparse.Namespace(state=state, changelog=notes, smart_release=None,
                                            top=top, output=root / "preview.md", no_write=True,
                                            image=image, no_image=False, dry_run=True, token="test-token",
                                            parse_mode="Markdown", chat_id="test-chat", no_state_update=False)
            with patch.object(module, "parse_args", return_value=args), patch.object(module, "load_smart_release", return_value=self.smart):
                args.smart_release = root / "release.json"
                with patch("builtins.print"), patch.object(module, "post_to_telegram") as sender:
                    self.assertEqual(module.main(), 0)
                    sender.assert_not_called()
                self.assertEqual(state.read_bytes(), original)
                args.dry_run = False
                with patch.object(module, "post_to_telegram", side_effect=module.ScriptError("unknown delivery")):
                    with self.assertRaisesRegex(module.ScriptError, "unknown delivery"):
                        module.main()
                self.assertEqual(state.read_bytes(), original)
                with patch("builtins.print"), patch.object(module, "post_to_telegram") as sender:
                    self.assertEqual(module.main(), 0)
                    sender.assert_called_once()
                self.assertEqual(module.load_broadcast_state(state)["telegram"]["last_announced"]["smart"], self.smart)


class XPostPublisherTests(unittest.TestCase):
    def setUp(self) -> None:
        self.module = load_script(f"x_post_test_{id(self)}", "x-post.py")
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name)
        self.image = self.root / "card.png"
        self.image.write_bytes(b"\x89PNG\r\n\x1a\nfixture")
        self.state = self.root / "state.json"
        self.state.write_text('{"schema_version": 1, "posts": []}\n', encoding="utf-8")

    def tearDown(self) -> None:
        self.temporary.cleanup()

    def request(self, text: str = "release text", smart_release: dict | None = None):
        return self.module.PublishRequest(account="@llqoli", text=text, image=self.image, smart_release=smart_release)

    def test_smart_receipt_records_commit_and_blocks_same_source_with_new_text(self) -> None:
        module = self.module
        smart = {"tag": "smart-test", "maintenance_commit": "a" * 40, "upstream_commit": "b" * 40,
                 "manifest_sha256": "c" * 64, "release_sha256": "d" * 64}
        url = module.smart_release_url(smart)

        class FakePublisher:
            def publish(self, post):
                return module.PublishReceipt(post.request.account, "https://x.com/llqoli/status/123",
                                             post.text_sha256, post.image_sha256, post.fingerprint, True)

            def verify_existing(self, post, status_url):
                return self.publish(post)

        with self.assertRaisesRegex(module.ScriptError, "--smart-release"):
            module.prepare_post(self.request(url))
        with self.assertRaisesRegex(module.ScriptError, "exact.*URL"):
            module.prepare_post(self.request("unrelated announcement", smart))
        original = self.state.read_bytes()
        request = self.request(url, smart)
        with patch.object(FakePublisher, "publish", side_effect=module.ScriptError("unknown delivery")):
            with self.assertRaisesRegex(module.ScriptError, "unknown delivery"):
                module.publish_once(request, self.state, FakePublisher())
        self.assertEqual(self.state.read_bytes(), original)
        for existing in (False, True):
            with self.subTest(existing=existing):
                self.state.write_bytes(original)
                if existing:
                    module.verify_existing_once(request, self.state, FakePublisher(), "https://x.com/llqoli/status/123")
                else:
                    module.publish_once(request, self.state, FakePublisher())
                self.assertEqual(module.load_state(self.state)["posts"][-1]["smart_release"], smart)
                with self.assertRaisesRegex(module.ScriptError, "already published"):
                    module.publish_once(self.request("different wording\n" + url, smart), self.state, FakePublisher())

    def test_tco_links_are_verified_by_their_resolved_targets(self) -> None:
        core_url = "https://github.com/qoli/localClash/releases/tag/v0.1.60"
        luci_url = "https://github.com/qoli/localclash-luci/releases/tag/v0.1.0-52"
        redirects = {
            "https://t.co/core": core_url,
            "https://t.co/luci": f"{luci_url}/",
        }

        missing = self.module.missing_expected_link_targets(
            [core_url, luci_url],
            list(redirects),
            redirects.__getitem__,
        )

        self.assertEqual(missing, [])

    def test_url_wrapping_does_not_fail_visible_text_verification(self) -> None:
        expected = "\n".join(
            (
                "localClash 更新",
                "Core: https://github.com/qoli/localClash/releases/tag/v0.1.63",
                "LuCI: https://github.com/qoli/localclash-luci/releases/tag/v0.1.0-55",
            )
        )
        actual = "\n".join(
            (
                "localClash 更新",
                "Core: https://github.com/qoli/localClash/releases/tag/",
                "v0.1.63…",
                "LuCI: https://github.com/qoli/localclash-luci/releases/",
                "tag/v0.1.0-55…",
            )
        )

        missing = self.module.missing_expected_text_fragments(expected, actual)

        self.assertEqual(missing, [])

    def test_browser_short_link_resolver_closes_temporary_page(self) -> None:
        class FakePage:
            url = "https://t.co/core"
            closed = False

            def goto(self, url, wait_until):
                self.url = "https://github.com/qoli/localClash/releases/tag/v0.1.63"
                self.wait_until = wait_until

            def close(self):
                self.closed = True

        page = FakePage()

        class FakeContext:
            def new_page(self):
                return page

        resolved = self.module.resolve_short_url_in_browser(FakeContext(), "https://t.co/core")

        self.assertEqual(
            resolved,
            "https://github.com/qoli/localClash/releases/tag/v0.1.63",
        )
        self.assertEqual(page.wait_until, "domcontentloaded")
        self.assertTrue(page.closed)

    def test_verify_existing_once_records_without_publishing(self) -> None:
        module = self.module
        request = self.request(
            "Core: https://github.com/qoli/localClash/releases/tag/v0.1.63"
        )
        prepared = module.prepare_post(request)

        class FakeVerifier:
            calls = 0

            def verify_existing(self, post, status_url):
                self.calls += 1
                return module.PublishReceipt(
                    account=post.request.account,
                    status_url=status_url,
                    text_sha256=post.text_sha256,
                    image_sha256=post.image_sha256,
                    fingerprint=post.fingerprint,
                    verified=True,
                )

        verifier = FakeVerifier()
        receipt = module.verify_existing_once(
            request,
            self.state,
            verifier,
            "https://x.com/llqoli/status/2092603498739449955",
        )

        self.assertEqual(verifier.calls, 1)
        self.assertEqual(receipt.status_url, "https://x.com/llqoli/status/2092603498739449955")
        saved = json.loads(self.state.read_text(encoding="utf-8"))
        self.assertEqual(saved["posts"], [module.asdict(receipt)])

    def test_publish_once_records_verified_receipt(self) -> None:
        module = self.module
        prepared = module.prepare_post(self.request())

        class FakePublisher:
            calls = 0

            def publish(self, post):
                self.calls += 1
                return module.PublishReceipt(
                    account=post.request.account,
                    status_url="https://x.com/llqoli/status/123",
                    text_sha256=post.text_sha256,
                    image_sha256=post.image_sha256,
                    fingerprint=post.fingerprint,
                    verified=True,
                )

        publisher = FakePublisher()
        receipt = module.publish_once(prepared.request, self.state, publisher)
        self.assertEqual(publisher.calls, 1)
        self.assertEqual(receipt.status_url, "https://x.com/llqoli/status/123")
        saved = json.loads(self.state.read_text(encoding="utf-8"))
        self.assertEqual(saved["posts"], [module.asdict(receipt)])

    def test_duplicate_fingerprint_fails_before_publisher(self) -> None:
        module = self.module
        prepared = module.prepare_post(self.request())
        self.state.write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "posts": [
                        {
                            "account": "@llqoli",
                            "status_url": "https://x.com/llqoli/status/123",
                            "text_sha256": prepared.text_sha256,
                            "image_sha256": prepared.image_sha256,
                            "fingerprint": prepared.fingerprint,
                            "verified": True,
                        }
                    ],
                }
            ),
            encoding="utf-8",
        )

        class UnexpectedPublisher:
            def publish(self, post):
                raise AssertionError("publisher must not be called for a duplicate")

        with self.assertRaisesRegex(module.ScriptError, "already published"):
            module.publish_once(prepared.request, self.state, UnexpectedPublisher())

    def test_missing_or_malformed_state_fails_explicitly(self) -> None:
        missing = self.root / "missing.json"
        with self.assertRaisesRegex(self.module.ScriptError, "Missing X broadcast state"):
            self.module.load_state(missing)
        self.state.write_text("{}", encoding="utf-8")
        with self.assertRaisesRegex(self.module.ScriptError, "schema_version"):
            self.module.load_state(self.state)

    def test_empty_text_and_missing_image_fail_explicitly(self) -> None:
        with self.assertRaisesRegex(self.module.ScriptError, "must not be empty"):
            self.module.prepare_post(self.request("  "))
        missing_request = self.module.PublishRequest(
            account="@llqoli", text="release text", image=self.root / "missing.png"
        )
        with self.assertRaisesRegex(self.module.ScriptError, "image file not found"):
            self.module.prepare_post(missing_request)
        invalid_image = self.root / "invalid.png"
        invalid_image.write_bytes(b"not-an-image")
        with self.assertRaisesRegex(self.module.ScriptError, "must be a PNG"):
            self.module.prepare_post(
                self.module.PublishRequest(account="@llqoli", text="release text", image=invalid_image)
            )

    def test_composer_requires_exact_inner_text_image_and_enabled_button(self) -> None:
        module = self.module
        module.validate_composer("expected", "expected", 1, True)
        with self.assertRaisesRegex(module.ScriptError, "text mismatch"):
            module.validate_composer("expected", "", 1, True)
        with self.assertRaisesRegex(module.ScriptError, "exactly one image"):
            module.validate_composer("expected", "expected", 0, True)
        with self.assertRaisesRegex(module.ScriptError, "button is disabled"):
            module.validate_composer("expected", "expected", 1, False)

    def test_failed_publish_does_not_mutate_state_or_retry(self) -> None:
        module = self.module
        original = self.state.read_text(encoding="utf-8")

        class FailingPublisher:
            calls = 0

            def publish(self, post):
                self.calls += 1
                raise module.ScriptError("unknown submission state; do not retry")

        publisher = FailingPublisher()
        with self.assertRaisesRegex(module.ScriptError, "do not retry"):
            module.publish_once(self.request(), self.state, publisher)
        self.assertEqual(publisher.calls, 1)
        self.assertEqual(self.state.read_text(encoding="utf-8"), original)

    def test_create_tweet_response_requires_numeric_status_id(self) -> None:
        valid = {"data": {"create_tweet": {"tweet_results": {"result": {"rest_id": "456"}}}}}
        self.assertEqual(self.module.extract_status_id(valid), "456")
        with self.assertRaisesRegex(self.module.ScriptError, "valid numeric rest_id"):
            self.module.extract_status_id(
                {"data": {"create_tweet": {"tweet_results": {"result": {"rest_id": "bad"}}}}}
            )

    def test_arc_adapter_contains_one_post_click_and_no_retry_loop(self) -> None:
        source = inspect.getsource(self.module.ArcCDPPublisher._publish_in_page)
        tree = ast.parse(textwrap.dedent(source))
        post_clicks = [
            node
            for node in ast.walk(tree)
            if isinstance(node, ast.Call)
            and isinstance(node.func, ast.Attribute)
            and isinstance(node.func.value, ast.Name)
            and node.func.value.id == "post_button"
            and node.func.attr == "click"
        ]
        retry_loops = [node for node in ast.walk(tree) if isinstance(node, (ast.For, ast.While))]
        self.assertEqual(len(post_clicks), 1)
        self.assertEqual(retry_loops, [])
        self.assertIn("editor.fill(post.request.text)", source)
        self.assertNotIn("editor.press_sequentially", source)

        self.assertIn(
            "page.locator('div[role=\"dialog\"][aria-modal=\"true\"]')",
            source,
        )
        for scoped_locator in (
            "composer.locator('div[data-testid=\"tweetTextarea_0\"]')",
            "composer.locator('input[data-testid=\"fileInput\"]')",
            "composer.locator('div[data-testid=\"attachments\"] img')",
            "composer.locator('button[data-testid=\"tweetButton\"]')",
        ):
            self.assertIn(scoped_locator, source)
        self.assertNotIn(
            "page.locator('div[data-testid=\"tweetTextarea_0\"]')",
            source,
        )

        adapter_source = inspect.getsource(self.module.ArcCDPPublisher.publish)
        adapter_tree = ast.parse(textwrap.dedent(adapter_source))
        forbidden_browser_calls = [
            node.func.attr
            for node in ast.walk(adapter_tree)
            if isinstance(node, ast.Call)
            and isinstance(node.func, ast.Attribute)
            and isinstance(node.func.value, ast.Name)
            and node.func.value.id == "browser"
            and node.func.attr in {"new_context", "close"}
        ]
        self.assertEqual(forbidden_browser_calls, [])
        closes_temporary_page_in_finally = any(
            isinstance(statement, ast.Expr)
            and isinstance(statement.value, ast.Call)
            and isinstance(statement.value.func, ast.Attribute)
            and isinstance(statement.value.func.value, ast.Name)
            and statement.value.func.value.id == "page"
            and statement.value.func.attr == "close"
            for node in ast.walk(adapter_tree)
            if isinstance(node, ast.Try)
            for statement in node.finalbody
        )
        self.assertTrue(closes_temporary_page_in_finally)


if __name__ == "__main__":
    unittest.main()

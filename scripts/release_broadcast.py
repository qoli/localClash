"""Published Smart source identities shared by the announcement tools."""

from __future__ import annotations

import hashlib
import json
import re
from pathlib import Path


SMART_REPOSITORY = "qoli/mihomo-smart-maintenance"


class ScriptError(RuntimeError):
    pass


def validate_smart_release(value: dict) -> None:
    if not isinstance(value, dict):
        raise ScriptError("Smart announcement identity must be an object.")
    tag = value.get("tag")
    if not isinstance(tag, str) or not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]*", tag) or tag in {"alpha", "latest"}:
        raise ScriptError("Smart announcement requires an immutable release tag.")
    for field in ("maintenance_commit", "upstream_commit"):
        if not isinstance(value.get(field), str) or not re.fullmatch(r"[0-9a-f]{40}", value[field]):
            raise ScriptError(f"Smart {field} must be a full commit SHA.")
    for field in ("manifest_sha256", "release_sha256"):
        if not isinstance(value.get(field), str) or not re.fullmatch(r"[0-9a-f]{64}", value[field]):
            raise ScriptError(f"Smart {field} must be a full SHA-256.")


def load_smart_release(path: Path) -> dict:
    try:
        payload = path.read_bytes()
        release = json.loads(payload)
    except (OSError, ValueError) as exc:
        raise ScriptError(f"Cannot read Smart release.json: {path}: {exc}") from exc
    if not isinstance(release, dict) or release.get("schema_version") != 1 or release.get("repository") != SMART_REPOSITORY:
        raise ScriptError("Smart release.json must identify qoli/mihomo-smart-maintenance, schema 1.")
    value = {field: release.get(field) for field in ("tag", "maintenance_commit", "upstream_commit", "manifest_sha256")}
    value["release_sha256"] = hashlib.sha256(payload).hexdigest()
    validate_smart_release(value)
    identity = release.get("identity")
    if not isinstance(identity, dict) or any(identity.get(field) != value[field] for field in ("upstream_commit", "manifest_sha256")):
        raise ScriptError("Smart release.json source identity disagrees with its release metadata.")
    return value


def smart_release_url(value: dict) -> str:
    return f"https://github.com/{SMART_REPOSITORY}/releases/tag/{value['tag']}"


def validate_smart_block(title: str, release_url: str | None, value: dict | None) -> None:
    if value is None:
        raise ScriptError("Mihomo Smart announcements require --smart-release with the published release.json.")
    validate_smart_release(value)
    if title.lower() != f"Mihomo Smart {value['tag']}".lower() or release_url != smart_release_url(value):
        raise ScriptError("Mihomo Smart announcement title/Release link does not match release.json.")

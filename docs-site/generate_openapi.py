#!/usr/bin/env python3
"""Derive an OpenAPI 3.0.3 document from docs/reference/api.md (or docs-en/).

Keeping the OpenAPI spec derived from api.md ensures the interactive ReDoc
explorer stays 100% synchronized with the authoritative route inventory without
duplicating 450+ endpoints in version control.
"""

from __future__ import annotations

import json
import re
from pathlib import Path

HTTP_METHODS = {"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}
PATH_PARAM_RE = re.compile(r"\{([A-Za-z0-9_.-]+)\}")
MD_LINK_RE = re.compile(r"\[([^\]]+)\]\(([^)]+)\)")
SPLIT_ROW_RE = re.compile(r"(?<!\\)\|")


def _split_row(line: str) -> list[str]:
    inner = line.strip()
    if inner.startswith("|"):
        inner = inner[1:]
    if inner.endswith("|"):
        inner = inner[:-1]
    return [cell.strip().replace("\\|", "|") for cell in SPLIT_ROW_RE.split(inner)]


def _clean_summary(text: str) -> str:
    plain = MD_LINK_RE.sub(r"\1", text).replace("`", "")
    # Take the first clause as a concise operation summary.
    for sep in ("。", "；", "; ", ". "):
        idx = plain.find(sep)
        if 0 < idx <= 96:
            return plain[:idx].strip()
    return (plain[:93].rstrip() + "…") if len(plain) > 96 else plain.strip()


def _security_for(auth: str) -> list[dict[str, list]]:
    lower = auth.lower()
    if not lower or lower in ("无", "none", "-", "—"):
        return []
    if "节点" in auth or "node token" in lower:
        return [{"NodeToken": []}]
    if "管理会话" in auth or "admin session" in lower or "login session" in lower:
        if "平台" in auth or "platform" in lower:
            return [{"BearerJWT": []}, {"PlatformToken": []}, {"SessionCookie": []}]
        return [{"BearerJWT": []}, {"SessionCookie": []}]
    if "jwt" in lower or "admin" in lower:
        return [{"BearerJWT": []}, {"PlatformToken": []}, {"SessionCookie": []}]
    return [{"BearerJWT": []}, {"PlatformToken": []}]


def parse_api_markdown(text: str, language: str = "zh") -> dict:
    """Parse route tables in api.md into an OpenAPI 3.0.3 mapping."""
    lines = text.splitlines()
    current_tag = None
    in_table = False
    col_method = 0
    col_path = 1
    col_desc = 2
    col_auth = 3

    paths: dict[str, dict] = {}
    tags_seen: list[str] = []
    seen_op_ids: dict[str, int] = {}

    for line in lines:
        if line.startswith("## "):
            heading = line[3:].strip()
            heading = re.sub(r"\s+\{#[^}]+\}$", "", heading).strip()
            in_table = False
            if any(
                skip in heading
                for skip in (
                    "路由的动作",
                    "路由与契约维护",
                    "Actions for Routes",
                    "Route Actions",
                    "Route and Contract Maintenance",
                    "鉴权模型",
                    "Authentication Model",
                )
            ):
                current_tag = None
            else:
                current_tag = heading
            continue

        if current_tag is None:
            continue

        if line.startswith("|") and "Method" in line and "Path" in line:
            headers = [h.lower() for h in _split_row(line)]
            try:
                col_method = headers.index("method")
                col_path = headers.index("path")
            except ValueError:
                in_table = False
                continue
            col_auth = next(
                (i for i, h in enumerate(headers) if "鉴权" in h or "auth" in h),
                len(headers) - 1,
            )
            col_desc = next(
                (
                    i
                    for i, h in enumerate(headers)
                    if i not in (col_method, col_path, col_auth)
                ),
                2,
            )
            in_table = True
            continue

        if not in_table:
            continue

        if not line.startswith("|"):
            in_table = False
            continue
        if re.match(r"^\|\s*[-:]+", line):
            continue

        cols = _split_row(line)
        if len(cols) <= max(col_method, col_path):
            continue
        method = cols[col_method].strip("` ").upper()
        raw_path = cols[col_path].strip("` ").split(" ", 1)[0]
        if method not in HTTP_METHODS or not raw_path.startswith("/"):
            continue

        # Strip query hints from OpenAPI path key while keeping them in description.
        path_key, _, query_hint = raw_path.partition("?")
        description = cols[col_desc] if col_desc < len(cols) else ""
        auth = cols[col_auth] if col_auth < len(cols) else ""

        if current_tag not in tags_seen:
            tags_seen.append(current_tag)

        params = []
        for pname in PATH_PARAM_RE.findall(path_key):
            params.append(
                {
                    "name": pname,
                    "in": "path",
                    "required": True,
                    "schema": {"type": "string"},
                }
            )

        base_id = re.sub(r"[^a-zA-Z0-9]+", "_", f"{method.lower()}_{path_key}").strip("_")
        count = seen_op_ids.get(base_id, 0)
        seen_op_ids[base_id] = count + 1
        op_id = base_id if count == 0 else f"{base_id}_{count + 1}"

        full_desc = description
        if query_hint:
            prefix = "查询参数示例" if language == "zh" else "Query hint"
            full_desc = f"{full_desc}\n\n{prefix}: `?{query_hint}`".strip()
        if auth:
            auth_label = "鉴权要求" if language == "zh" else "Authentication"
            full_desc = f"{full_desc}\n\n**{auth_label}**: `{auth}`".strip()

        op: dict = {
            "operationId": op_id,
            "tags": [current_tag],
            "summary": _clean_summary(description) or f"{method} {path_key}",
            "description": full_desc,
            "responses": {
                "200": {
                    "description": "请求成功（部分写接口返回 201 / 202 / 204）"
                    if language == "zh"
                    else "Success (write operations may return 201, 202, or 204)."
                },
                "401": {
                    "description": "未认证或会话/令牌无效（AUTHENTICATION_REQUIRED）"
                    if language == "zh"
                    else "Missing or invalid credentials (AUTHENTICATION_REQUIRED)."
                },
                "403": {
                    "description": "权限不足或平台令牌影响等级受限"
                    if language == "zh"
                    else "Insufficient role or platform token scope."
                },
            },
        }
        if params:
            op["parameters"] = params
        security = _security_for(auth)
        if security:
            op["security"] = security

        paths.setdefault(path_key, {})[method.lower()] = op

    is_zh = language == "zh"
    return {
        "openapi": "3.0.3",
        "info": {
            "title": "GPUWorks 管理 REST API" if is_zh else "GPUWorks Management REST API",
            "version": "v1",
            "description": (
                "本交互式文档自动从 `docs/reference/api.md` 的全量路由表生成，按资源分组展示所有控制面管理接口。"
                "OpenAI 兼容推理入口（`/v1/*`）详见《OpenAI 兼容网关》。"
                if is_zh
                else "Automatically derived from `docs-en/reference/api.md`, grouping every GPUWorks control-plane route by resource. "
                "For inference endpoints under `/v1/*`, see the OpenAI-Compatible Gateway reference."
            ),
        },
        "servers": [
            {
                "url": "http://127.0.0.1:8800",
                "description": "本地或集群控制面地址" if is_zh else "Control plane server",
            }
        ],
        "tags": [{"name": tag} for tag in tags_seen],
        "components": {
            "securitySchemes": {
                "BearerJWT": {
                    "type": "http",
                    "scheme": "bearer",
                    "bearerFormat": "JWT",
                    "description": "登录 `/api/v1/auth/login` 返回的管理会话 JWT。"
                    if is_zh
                    else "Management session JWT returned by `/api/v1/auth/login`.",
                },
                "PlatformToken": {
                    "type": "http",
                    "scheme": "bearer",
                    "bearerFormat": "gwp_...",
                    "description": "平台 API 令牌（按 `read` / `recoverable` / `write` 范围受限）。"
                    if is_zh
                    else "Platform API token (`gwp_...`), scoped by `read`, `recoverable`, or `write`.",
                },
                "SessionCookie": {
                    "type": "apiKey",
                    "in": "cookie",
                    "name": "gpuworks_session",
                    "description": "Web 控制台登录后写入的会话 Cookie。"
                    if is_zh
                    else "Browser session cookie set by `/api/v1/auth/login`.",
                },
                "NodeToken": {
                    "type": "apiKey",
                    "in": "header",
                    "name": "Authorization",
                    "description": "节点接入专用 token（用于 `/api/v1/agent/connect`）。"
                    if is_zh
                    else "Node onboarding token used for `/api/v1/agent/connect`.",
                },
            }
        },
        "paths": paths,
    }


def write_openapi(api_md: Path, output_json: Path, language: str = "zh") -> int:
    spec = parse_api_markdown(api_md.read_text(encoding="utf-8"), language=language)
    output_json.parent.mkdir(parents=True, exist_ok=True)
    output_json.write_text(json.dumps(spec, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return sum(len(ops) for ops in spec["paths"].values())


if __name__ == "__main__":
    root = Path(__file__).resolve().parents[1]
    out = Path(__file__).resolve().parent / "static" / "assets"
    zh_count = write_openapi(root / "docs" / "reference" / "api.md", out / "openapi.zh.json", "zh")
    en_count = write_openapi(root / "docs-en" / "reference" / "api.md", out / "openapi.en.json", "en")
    print(f"generated OpenAPI specs: zh={zh_count} operations, en={en_count} operations")

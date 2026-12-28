#!/usr/bin/env python3
"""Validate Grafana dashboards as code against the repo's metric catalog.

Checks:
  * dashboard JSON parses; uid/title/schemaVersion/panels/templating present; uid unique
  * panels have type, title, gridPos within the 24-column grid, and at least one target
  * every target expr is non-empty and uses the provisioned Prometheus datasource uid
  * every tick_* metric referenced in PromQL exists in internal/observability/metrics.go
    (histogram _bucket/_sum/_count suffixes are accepted)
  * every $variable referenced in PromQL is declared in templating
"""
from __future__ import annotations

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
METRICS_GO = ROOT / "internal/observability/metrics.go"
DASH_DIR = ROOT / "deploy/observability/grafana/dashboards"
DS_UID = "prometheus"
BUILTIN_VARS = {
    "__rate_interval", "__interval", "__interval_ms", "__range", "__range_s",
    "__range_ms", "__rate_interval_ms",
}
EXPR_TOKEN = re.compile(r"[A-Za-z_:][A-Za-z0-9_:]*")
VAR_REF = re.compile(r"\$([A-Za-z_][A-Za-z0-9_]*)")
METRIC_NAME = re.compile(r'Name:\s*"([a-z][a-z0-9_]*)"')


def load_catalog() -> tuple[set[str], set[str]]:
    src = METRICS_GO.read_text(encoding="utf-8")
    names = set(METRIC_NAME.findall(src))
    if not names:
        raise SystemExit(f"no metric names found in {METRICS_GO}")
    allowed = set(names)
    for n in names:
        allowed.update({n + "_bucket", n + "_sum", n + "_count"})
    return names, allowed


def ds_ok(ds) -> bool:
    return isinstance(ds, dict) and ds.get("uid") == DS_UID


def validate_dashboard(path: Path, allowed: set[str], seen_uids: set[str]) -> list[str]:
    errs: list[str] = []
    try:
        d = json.loads(path.read_text(encoding="utf-8"))
    except Exception as exc:  # noqa: BLE001
        return [f"{path.name}: invalid JSON: {exc}"]

    def err(msg: str) -> None:
        errs.append(f"{path.name}: {msg}")

    for key in ("uid", "title", "schemaVersion", "panels", "templating"):
        if key not in d:
            err(f"missing required field {key!r}")
    uid = d.get("uid", "")
    if not isinstance(uid, str) or not uid:
        err("uid must be a non-empty string")
    elif uid in seen_uids:
        err(f"duplicate uid {uid!r}")
    else:
        seen_uids.add(uid)
    if not isinstance(d.get("title"), str) or not d.get("title"):
        err("title must be a non-empty string")
    if not isinstance(d.get("schemaVersion"), int):
        err("schemaVersion must be an int")
    if not isinstance(d.get("tags"), list) or "tick-scheduler" not in d.get("tags", []):
        err("tags must contain 'tick-scheduler'")

    tmpl = d.get("templating", {}).get("list", [])
    variables = {t.get("name") for t in tmpl if isinstance(t, dict) and t.get("name")}
    for t in tmpl:
        if t.get("type") == "query" and not ds_ok(t.get("datasource")):
            err(f"templating variable {t.get('name')!r} must use datasource uid {DS_UID!r}")

    panels = d.get("panels")
    if not isinstance(panels, list) or not panels:
        err("panels must be a non-empty list")
        panels = []
    ids: set[int] = set()
    for i, p in enumerate(panels):
        where = f"panel[{i}] {p.get('title', '')!r}"
        pid = p.get("id")
        if not isinstance(pid, int):
            err(f"{where}: id must be an int")
        elif pid in ids:
            err(f"{where}: duplicate panel id {pid}")
        else:
            ids.add(pid)
        for key in ("type", "title"):
            if not isinstance(p.get(key), str) or not p.get(key):
                err(f"{where}: missing {key}")
        gp = p.get("gridPos")
        if not isinstance(gp, dict) or not all(isinstance(gp.get(k), int) for k in ("x", "y", "w", "h")):
            err(f"{where}: gridPos must contain integer x,y,w,h")
        else:
            if gp["w"] <= 0 or gp["h"] <= 0 or gp["x"] < 0 or gp["y"] < 0 or gp["x"] + gp["w"] > 24:
                err(f"{where}: gridPos {gp} out of the 24-column grid")
        if not ds_ok(p.get("datasource")):
            err(f"{where}: datasource must be uid {DS_UID!r}")
        targets = p.get("targets")
        if not isinstance(targets, list) or not targets:
            err(f"{where}: must have at least one target")
            continue
        for j, tg in enumerate(targets):
            expr = tg.get("expr", "")
            if not isinstance(expr, str) or not expr.strip():
                err(f"{where} target[{j}]: empty expr")
                continue
            if not tg.get("refId"):
                err(f"{where} target[{j}]: missing refId")
            if not ds_ok(tg.get("datasource", p.get("datasource"))):
                err(f"{where} target[{j}]: datasource must be uid {DS_UID!r}")
            for tok in EXPR_TOKEN.findall(expr):
                if tok.startswith("tick_") and tok not in allowed:
                    err(f"{where} target[{j}]: unknown metric {tok!r} (not exported in metrics.go)")
            for var in VAR_REF.findall(expr):
                if var not in variables and var not in BUILTIN_VARS:
                    err(f"{where} target[{j}]: undeclared variable ${var}")
    return errs


def main() -> int:
    catalog, allowed = load_catalog()
    files = sorted(DASH_DIR.glob("*.json"))
    if not files:
        print(f"ERROR: no dashboards found in {DASH_DIR}")
        return 1
    seen: set[str] = set()
    errors: list[str] = []
    for f in files:
        errors.extend(validate_dashboard(f, allowed, seen))
    if errors:
        print(f"dashboard validation FAILED ({len(errors)} error(s)):")
        for e in errors:
            print("  -", e)
        return 1
    print(f"dashboard validation OK: {len(files)} dashboards, {len(catalog)} catalog metrics, uids={sorted(seen)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())

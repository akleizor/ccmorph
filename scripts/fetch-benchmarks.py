#!/usr/bin/env python3
"""Build a router snapshot from LMArena, OpenRouter and Artificial Analysis.

Artificial Analysis data attribution: https://artificialanalysis.ai/.
"""
import argparse
import datetime as dt
import io
import json
import math
import os
import re
import urllib.request

import pyarrow.parquet as parquet

ARENA = "https://huggingface.co/datasets/lmarena-ai/leaderboard-dataset/resolve/main/{}/latest-00000-of-00001.parquet"
OPENROUTER = "https://openrouter.ai/api/v1/models"
AA = "https://artificialanalysis.ai/api/v2/language/models/free?limit=200"


def fetch(url, headers=None):
    request = urllib.request.Request(url, headers={"User-Agent": "ccmorph-benchmarks", **(headers or {})})
    with urllib.request.urlopen(request, timeout=60) as response:
        return response.read()


def identity(name):
    name = re.sub(r"\s*\((?:minimal|none|low|medium|high|xhigh|max|thinking)\)\s*$", "", name, flags=re.I)
    return re.sub(r"[^a-z0-9]+", "-", name.lower().rsplit("/", 1)[-1]).strip("-")


def number(value):
    try:
        value = float(value)
    except (TypeError, ValueError):
        return None
    return value if math.isfinite(value) and value >= 0 else None


def build(base=None):
    fields = {"text": {"creative_writing": "writingElo", "chinese": "chineseElo"},
              "vision": {"overall": "visionElo"}, "webdev": {"overall": "webdevElo"},
              "search": {"overall": "searchElo"}}
    arena_fields = {field for categories in fields.values() for field in categories.values()}
    models = {identity(row["id"]): row.copy() for row in (base or {}).get("models", [])}
    for model in models.values():
        for field in arena_fields:
            model.pop(field, None)

    def entry(name):
        key = identity(name)
        if not key:
            raise ValueError("empty model identity")
        return key, models.setdefault(key, {"id": key})

    for config, categories in fields.items():
        rows = parquet.read_table(io.BytesIO(fetch(ARENA.format(config)))).to_pylist()
        for row in rows:
            field = categories.get(row.get("category"))
            score = number(row.get("rating"))
            if field and score is not None and row.get("model_name"):
                _, model = entry(row["model_name"])
                model[field] = max(model.get(field, 0), round(score, 1))
    for row in json.loads(fetch(OPENROUTER))["data"]:
        key = identity(row.get("id", ""))
        if key not in models:
            continue
        price = row.get("pricing") or {}
        for source, target in (("prompt", "priceIn"), ("completion", "priceOut")):
            value = number(price.get(source))
            if value is not None:
                models[key][target] = value * 1_000_000
    if key := os.environ.get("AA_API_KEY"):
        page = 1
        seen = set()
        while True:
            result = json.loads(fetch(f"{AA}&page={page}", {"x-api-key": key}))
            for row in result["data"]:
                name = row.get("slug") or row.get("name")
                if not name:
                    continue
                model_key, model = entry(name)
                if model_key not in seen:
                    seen.add(model_key)
                    for field in ("eng", "intel", "variants", "costPerTask"):
                        model.pop(field, None)
                if row.get("release_date"):
                    model["releaseDate"] = row["release_date"]
                pricing = row.get("pricing") or {}
                for source, target in (("price_1m_input_tokens", "priceIn"), ("price_1m_output_tokens", "priceOut")):
                    price = number(pricing.get(source))
                    if price is not None:
                        model[target] = price
                evaluations = row.get("evaluations") or {}
                cost = ((row.get("artificial_analysis_intelligence_index_cost") or {}).get("cost_per_task") or {})
                values = {"eng": number(evaluations.get("artificial_analysis_engineering_index")),
                          "intel": number(evaluations.get("artificial_analysis_intelligence_index")),
                          "costPerTask": number(cost.get("total_cost"))}
                values = {k: v for k, v in values.items() if v is not None}
                match = re.search(r"\((minimal|none|low|medium|high|xhigh|max)\)", row.get("name", ""), re.I)
                if match and values:
                    variant = {"effort": match.group(1).lower(), **values}
                    model.setdefault("variants", []).append(variant)
                for field in ("eng", "intel"):
                    if field in values and values[field] >= model.get(field, -1):
                        model[field] = values[field]
                        if field == "intel" and "costPerTask" in values:
                            model["costPerTask"] = values["costPerTask"]
            if not result.get("pagination", {}).get("has_more"):
                break
            if page >= 10:
                raise ValueError("Artificial Analysis pagination exceeded 10 pages")
            page += 1
    return {"fetchedAt": dt.datetime.now(dt.timezone.utc).isoformat().replace("+00:00", "Z"),
            "models": sorted(models.values(), key=lambda model: model["id"])}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", default="benchmarks.json")
    parser.add_argument("--base", help="existing snapshot whose AA scores should be retained")
    args = parser.parse_args()
    base = None
    if args.base:
        with open(args.base, encoding="utf-8") as source:
            base = json.load(source)
    snapshot = build(base)
    if len(snapshot["models"]) < 50:
        raise ValueError("incomplete benchmark snapshot")
    with open(args.out, "w", encoding="utf-8") as out:
        json.dump(snapshot, out, separators=(",", ":"), allow_nan=False)
        out.write("\n")


if __name__ == "__main__":
    main()

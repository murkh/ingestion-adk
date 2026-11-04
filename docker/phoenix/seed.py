"""Sync bedrock-mantle into Phoenix (v21 GraphQL): Playground provider + every mantle model with AWS list prices.

Prices: public AWS Price List (OnDemand, standard tier). Cache-read priced at input (no discount).
Idempotent. Re-run: docker compose --profile phoenix run --rm phoenix-seed   |   self-check: python seed.py --selftest
"""
import json, os, re, sys, time, urllib.request

PHOENIX = os.environ.get("PHOENIX", "http://phoenix:6006")
PROVIDER = "bedrock-mantle"
PRICE_URL = "https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/{svc}/current/{region}/index.json"
SERVICES = ("AmazonBedrock", "AmazonBedrockFoundationModels")


def http(url, body=None, headers=None):
    req = urllib.request.Request(url, json.dumps(body).encode() if body else None,
                                 {"content-type": "application/json", **(headers or {})})
    with urllib.request.urlopen(req, timeout=120) as r:
        return json.load(r)


def gql(query, **variables):
    out = http(PHOENIX + "/graphql", {"query": query, "variables": variables})
    if out.get("errors"):
        sys.exit(f"graphql error: {out['errors']}")
    return out["data"]


def usage_match(model_id, usagetype):
    """'input'/'output' if usagetype is the standard on-demand token price for model_id, else None."""
    m = re.search(r"-" + re.escape(model_id) + r"(?:-mantle)?-(input|output)-tokens(?:-standard)?$", usagetype)
    return m and m.group(1)


def prices(model_ids, region):
    """{model_id: {'input': usd_per_mtok, 'output': usd_per_mtok}} from the AWS price list."""
    found = {}
    for svc in SERVICES:
        offer = http(PRICE_URL.format(svc=svc, region=region))
        for sku, p in offer["products"].items():
            ut = p.get("attributes", {}).get("usagetype", "")
            for mid in model_ids:
                kind = usage_match(mid, ut)
                if not kind:
                    continue
                for term in offer["terms"].get("OnDemand", {}).get(sku, {}).values():
                    for dim in term["priceDimensions"].values():
                        unit = dim["unit"].lower()
                        mult = 1000 if unit.startswith("1k") else 1 if unit.startswith("1m") else None
                        if mult is None:
                            sys.exit(f"unknown price unit {dim['unit']!r} for {ut}")
                        found.setdefault(mid, {})[kind] = round(float(dim["pricePerUnit"]["USD"]) * mult, 6)
    return {k: v for k, v in found.items() if {"input", "output"} <= v.keys()}


def costs(p):
    return [{"tokenType": "input", "kind": "PROMPT", "costPerMillionTokens": p["input"]},
            {"tokenType": "cache_read", "kind": "PROMPT", "costPerMillionTokens": p["input"]},
            {"tokenType": "output", "kind": "COMPLETION", "costPerMillionTokens": p["output"]}]


def sync_provider(base, key):
    cfg = {"openai": {"openaiAuthenticationMethod": {"apiKey": key}, "openaiClientKwargs": {"baseUrl": base},
                      "openaiApiType": "CHAT_COMPLETIONS"}}
    nodes = [e["node"] for e in gql("{generativeModelCustomProviders(first:100){edges{node{id name}}}}")
             ["generativeModelCustomProviders"]["edges"]]
    hit = next((n for n in nodes if n["name"].lower() == PROVIDER), None)
    if hit:
        gql("mutation($i:PatchGenerativeModelCustomProviderMutationInput!){patchGenerativeModelCustomProvider(input:$i){__typename}}",
            i={"id": hit["id"], "provider": "OPENAI", "clientConfig": cfg})
        print(f"provider {hit['name']} patched")
    else:
        gql("mutation($i:CreateGenerativeModelCustomProviderMutationInput!){createGenerativeModelCustomProvider(input:$i){__typename}}",
            i={"name": PROVIDER, "provider": "OPENAI", "clientConfig": cfg})
        print(f"provider {PROVIDER} created")


def sync_models(priced):
    existing = {n["name"]: n for n in (e["node"] for e in gql(
        "{generativeModels(first:5000){edges{node{id name kind tokenPrices{tokenType kind costPerMillionTokens}}}}}")
        ["generativeModels"]["edges"])}
    tally = {"created": 0, "updated": 0, "unchanged": 0, "built-in kept": 0}
    for mid, p in sorted(priced.items()):
        want = costs(p)
        body = {"name": mid, "provider": "aws", "namePattern": "^" + re.escape(mid) + "$", "costs": want}
        cur = existing.get(mid)
        if cur is None:
            gql("mutation($i:CreateModelMutationInput!){createModel(input:$i){__typename}}", i=body)
            tally["created"] += 1
        elif cur["kind"] == "BUILT_IN":
            tally["built-in kept"] += 1
        elif {tuple(c.values()) for c in cur["tokenPrices"]} != {tuple(c.values()) for c in want}:
            gql("mutation($i:UpdateModelMutationInput!){updateModel(input:$i){__typename}}", i={"id": cur["id"], **body})
            tally["updated"] += 1
        else:
            tally["unchanged"] += 1
    print("models:", ", ".join(f"{k} {v}" for k, v in tally.items()))


def selftest():
    assert usage_match("moonshotai.kimi-k2.5", "APS3-moonshotai.kimi-k2.5-input-tokens") == "input"
    assert usage_match("moonshotai.kimi-k3", "APS3-moonshotai.kimi-k3-mantle-output-tokens-standard") == "output"
    for bad in ("-flex", "-batch", "-global-flex", "-priority"):
        assert usage_match("moonshotai.kimi-k2.5", "APS3-moonshotai.kimi-k2.5-input-tokens" + bad) is None
    assert usage_match("moonshotai.kimi-k2", "APS3-moonshotai.kimi-k2.5-input-tokens") is None
    print("selftest ok")


def main():
    base, key = os.environ["LLM_BASE_URL"].rstrip("/"), os.environ["LLM_API_KEY"]
    region = os.environ.get("AWS_REGION") or re.search(r"bedrock-mantle\.([a-z0-9-]+)\.", base).group(1)
    for _ in range(60):
        try:
            urllib.request.urlopen(PHOENIX + "/healthz", timeout=5); break
        except OSError:
            time.sleep(2)
    else:
        sys.exit("phoenix not up")
    sync_provider(base, key)
    ids = [m["id"] for m in http(base + "/models", headers={"authorization": "Bearer " + key})["data"]]
    priced = prices(ids, region)
    sync_models(priced)
    unpriced = sorted(set(ids) - priced.keys())
    print(f"mantle models {len(ids)}, priced {len(priced)}, unpriced {len(unpriced)}: {', '.join(unpriced)}")


if __name__ == "__main__":
    selftest() if "--selftest" in sys.argv else main()

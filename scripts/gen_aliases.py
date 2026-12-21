#!/usr/bin/env python3
"""Regenerate internal/assets/aliases.json.

Matches THORChain pool assets to 1Click asset ids so clients can keep using
the ids they already have (for example nep141:btc.omft.near for BTC.BTC).

Usage: scripts/gen_aliases.py [thornode_url] > internal/assets/aliases.json
"""
import json
import sys
import urllib.request

THORNODE = sys.argv[1] if len(sys.argv) > 1 else "https://gateway.liquify.com/chain/thorchain_api"
ONECLICK = "https://1click.chaindefuser.com/v0/tokens"

# THORChain chain -> 1Click blockchain name
CHAINS = {"BTC": "btc", "ETH": "eth", "BSC": "bsc", "AVAX": "avax", "BASE": "base", "BCH": "bch",
          "LTC": "ltc", "DOGE": "doge", "SOL": "sol", "TRON": "tron", "XRP": "xrp", "ZEC": "zec"}


def get(url):
    req = urllib.request.Request(url, headers={"User-Agent": "thorswapapi-gen"})
    return json.load(urllib.request.urlopen(req, timeout=30))


def main():
    pools = get(THORNODE + "/thorchain/pools")
    tokens = get(ONECLICK)
    native, by_contract = {}, {}

    def rank(t):
        # Prefer the canonical bridged ids when a chain lists an asset twice.
        aid = t["assetId"]
        return (0 if aid.endswith(".omft.near") else 1 if aid.startswith("nep141:") else 2, aid)

    for t in sorted(tokens, key=rank, reverse=True):
        if t.get("contractAddress"):
            by_contract[(t["blockchain"], t["contractAddress"].upper())] = t
        else:
            native[(t["blockchain"], t["symbol"].upper())] = t
    out = []
    for p in sorted(pools, key=lambda p: p["asset"]):
        chain, _, rest = p["asset"].partition(".")
        symbol, _, contract = rest.partition("-")
        bc = CHAINS.get(chain)
        if not bc:
            continue
        t = by_contract.get((bc, contract.upper())) if contract else native.get((bc, symbol.upper()))
        if not t:
            continue
        entry = {"asset": p["asset"], "assetId": t["assetId"], "decimals": t["decimals"]}
        if t.get("contractAddress"):
            entry["contractAddress"] = t["contractAddress"]
        if t.get("coingeckoId"):
            entry["coingeckoId"] = t["coingeckoId"]
        out.append(entry)
    json.dump(out, sys.stdout, indent=1)
    sys.stdout.write("\n")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""Read-only USDT/BSC cost check. No order creation, withdrawal or address input."""
import argparse
from datetime import datetime, timezone
from decimal import Decimal
import json
import re
import sys

import binance_permission_probe as api

USDT = "0x55d398326f99059ff775485246999027b3197955"
ADDRESS = re.compile(r"0x[0-9a-fA-F]{40}")
SCALE = Decimal(100_000_000)


class Blocked(Exception):
    """Only fixed reason codes may cross the socket."""


def require(condition, reason):
    if not condition:
        raise Blocked(reason)


def number(value):
    require(isinstance(value, str) and re.fullmatch(r"\d{1,12}(?:\.\d{1,18})?", value, re.ASCII), "invalid_number")
    return Decimal(value)


def units(value):
    scaled = value * SCALE
    require(scaled == scaled.to_integral_value(), "precision")
    return int(scaled)


def snapshot(pair):
    def signed(endpoint):
        timestamp = api.request()["serverTime"]
        return api.request(pair, timestamp, endpoint=endpoint)

    permissions = signed(api.PERMISSIONS)
    require(permissions.get("ipRestrict") is True and permissions.get("enableReading") is True, "permissions")
    require(permissions.get("enableWithdrawals") is True, "permissions")
    for field in api.FIELDS:
        if field not in ("enableReading", "enableWithdrawals", "ipRestrict", "enableFixReadOnly"):
            require(permissions.get(field) is False, "permissions")
    travel = signed(api.TRAVEL)
    require(travel.get("questionnaireCountryCode") == "NIL", "travel_rule")
    coin, = [c for c in signed(api.COINS) if c["coin"] == "USDT"]
    net, = [n for n in coin["networkList"] if n["network"] == "BSC"]
    require(coin["withdrawAllEnable"] is True and net["withdrawEnable"] is True
            and net["busy"] is False and net["contractAddress"].lower() == USDT
            and net.get("withdrawTag", False) is False and net.get("denomination", 1) == 1, "network")
    return net, number(coin["free"])


def estimate(req, config, read):
    require(req["connection"] == config.connection and req["wallet"] == config.wallet, "binding")
    require(req["asset"] == "USDT" and req["network"] == "BEP20", "network")
    address = req["address"]
    require(ADDRESS.fullmatch(address) and int(address, 16) != 0, "address")
    expires = datetime.fromisoformat(req["expires_at"].replace("Z", "+00:00"))
    require(expires > datetime.now(timezone.utc), "expiry")
    require(type(req["minor"]) is int and req["minor"] > 0, "intent")
    amount = number(req["amount"])
    require(amount > 0, "invalid_number")
    net, free = read()
    fee, gross = amounts(amount, net, free)
    require(expires > datetime.now(timezone.utc), "expiry")
    return fee, gross


def amounts(amount, net, free):
    require(amount > 0, "invalid_number")
    units(amount)
    fee = number(net["withdrawFee"])
    units(fee)
    # Estimate based on fee deducted from gross. Never round a mismatched quote.
    gross = amount + fee
    step = number(net["withdrawIntegerMultiple"])
    require(step > 0 and gross % step == 0, "precision")
    require(number(net["withdrawMin"]) <= gross <= number(net["withdrawMax"]), "network_limits")
    require(gross <= free, "spot_balance")
    return fee, gross


def inspect(pair, target):
    amount = number(target)
    require(amount > 0, "invalid_number")
    units(amount)
    net, capital = snapshot(pair)
    spot = api.request(pair, api.request()["serverTime"], endpoint=api.SPOT)
    account, = [row for row in spot["balances"] if row["asset"] == "USDT"]
    free = number(account["free"])
    available = min(free, capital)
    fee = number(net["withdrawFee"])
    gross = amount + fee
    reasons = []
    if spot.get("canWithdraw") is not True:
        reasons.append("account_withdraw_disabled")
    if spot.get("accountType") != "SPOT":
        reasons.append("account_type")
    if free != capital:
        reasons.append("balance_mismatch")
    try:
        amounts(amount, net, available)
    except Blocked as err:
        reasons.append(str(err))
    return dict(read_only=True, checked_at=datetime.now(timezone.utc).isoformat(),
                network="BSC", coin="USDT", spot_free=free, capital_free=capital,
                locked=number(account["locked"]), minimum=number(net["withdrawMin"]),
                maximum=number(net["withdrawMax"]), step=number(net["withdrawIntegerMultiple"]),
                fee=fee, target_net=amount, estimated_gross=gross,
                shortfall=max(Decimal(0), gross-available), checks_failed=reasons,
                fee_model="deducted_from_gross_unverified", checkout_verified=False)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--net-usdt", required=True, help="Target receipt amount, decimal string")
    args = parser.parse_args()
    try:
        result = inspect(api.credentials(), args.net_usdt)
    except (Blocked, api.CheckError) as exc:
        sys.exit(str(exc))
    except Exception as exc:
        sys.exit("Preflight unavailable: " + type(exc).__name__)
    print(json.dumps(result, default=lambda value: format(value, "f")))
    return 2 if result["checks_failed"] else 0


if __name__ == "__main__":
    sys.exit(main())

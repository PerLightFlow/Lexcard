#!/usr/bin/env python3
"""Read Binance.com HMAC key restrictions. No withdrawal, transfer or redemption calls."""
import argparse
import getpass
import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import re
import stat
import sys
import warnings

DIRECTORY = Path.home() / ".config/lexcard/binance-probe"
CREDENTIALS = DIRECTORY / "credentials"
HOST = "api.binance.com"
SPOT = "/api/v3/account"
CLOCK = "/api/v3/time"
PERMISSIONS = "/sapi/v1/account/apiRestrictions"
COINS = "/sapi/v1/capital/config/getall"
TRAVEL = "/sapi/v1/localentity/questionnaire-requirements"
FIELDS = (
    "ipRestrict", "enableReading", "enableWithdrawals", "enableFutures",
    "permitsUniversalTransfer", "enableInternalTransfer", "enableSpotAndMarginTrading",
    "enableMargin", "enablePortfolioMarginTrading", "enableVanillaOptions",
    "enableFixApiTrade", "enableFixReadOnly",
)


class CheckError(Exception):
    pass


def check_private(path, mode):
    if path.st_uid != os.getuid() or path.st_mode != mode:
        raise CheckError("凭证目录必须为本人所有且权限为 700，凭证必须为本人所有的 600 普通文件。")


def validate(pair):
    if len(pair) != 2 or not all(re.fullmatch(r"[!-~]{16,256}", v) for v in pair):
        raise CheckError("请使用币安系统生成的 HMAC API Key 和 Secret。")
    return pair


def configure():
    if not sys.stdin.isatty():
        raise CheckError("请在交互式 SSH 终端运行 --configure。")
    DIRECTORY.mkdir(mode=0o700, parents=True, exist_ok=True)
    check_private(DIRECTORY.lstat(), stat.S_IFDIR | 0o700)
    if CREDENTIALS.exists():
        raise CheckError("凭证已存在，未覆盖。")
    warnings.simplefilter("error", getpass.GetPassWarning)
    pair = validate([getpass.getpass("Binance API Key: "), getpass.getpass("Secret: ")])
    with CREDENTIALS.open("x", encoding="ascii") as stream:
        stream.write("\n".join(pair) + "\n")
    print("已保存到", CREDENTIALS, "未发出网络请求。")


def credentials():
    if not CREDENTIALS.exists():
        raise CheckError("尚未配置凭证，请先在服务器终端运行 --configure。")
    check_private(DIRECTORY.lstat(), stat.S_IFDIR | 0o700)
    fd = os.open(CREDENTIALS, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, encoding="ascii") as stream:
        check_private(os.fstat(fd), stat.S_IFREG | 0o600)
        return validate(stream.read(1024).splitlines())


def request(pair=None, timestamp=None, *, endpoint=PERMISSIONS):
    path, headers = CLOCK, {}
    if pair is not None:
        if endpoint not in (PERMISSIONS, COINS, TRAVEL, SPOT):
            raise CheckError("不支持的只读接口。")
        key, secret = pair
        query = f"timestamp={int(timestamp)}&recvWindow=5000"
        signature = hmac.new(secret.encode(), query.encode(), hashlib.sha256).hexdigest()
        path = f"{endpoint}?{query}&signature={signature}"
        headers["X-MBX-APIKEY"] = key
    conn = http.client.HTTPSConnection(HOST, timeout=12)
    try:
        conn.request("GET", path, headers=headers)
        response = conn.getresponse()
        limit = 16 * 1024 * 1024 if endpoint == COINS else 1024 * 1024
        raw = response.read(limit + 1)
        if len(raw) > limit:
            raise CheckError("币安响应超出长度限制。")
        if response.status != 200:
            try:
                code = json.loads(raw).get("code")
            except (ValueError, AttributeError):
                code = None
            raise CheckError(f"HTTP {response.status}，币安错误码 {code if type(code) is int else '未知'}")
        data = json.loads(raw)
        if not isinstance(data, list if pair and endpoint == COINS else dict):
            raise CheckError("币安响应格式异常。")
        return data
    finally:
        conn.close()


def report(data):
    if not any(type(data.get(k)) is bool for k in FIELDS):
        raise CheckError("未获得有效权限数据。")
    for name in FIELDS:
        value = data.get(name)
        print(name, "开启" if value is True else "关闭" if value is False else "未知")
    if data.get("permitsUniversalTransfer") is False:
        print("通用划转：缺少官方要求的权限。")
    else:
        print("通用划转：不能排除转出风险。")
    print("合约专用划转：无法通过权限快照确认服务端是否拒绝。")
    if data.get("enableSpotAndMarginTrading") is False:
        print("Simple Earn 活期及定期赎回：接口标记为 TRADE，现货及杠杆交易已关闭，未验证实际拒绝。")
    else:
        print("Simple Earn 活期及定期赎回：不能排除赎回风险。")
    if data.get("ipRestrict") is not True:
        print("警告：未确认 IP 限制。")
    print("以上仅为权限快照，不证明资金隔离。")


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--configure", action="store_true", help="仅在本机隐藏输入并保存 HMAC 凭证")
    mode.add_argument("--public", action="store_true", help="仅测试公开时间接口")
    args = parser.parse_args()
    if args.configure:
        configure()
        return
    pair = None if args.public else credentials()
    timestamp = request()["serverTime"]
    if type(timestamp) is not int or timestamp <= 0:
        raise CheckError("币安时间无效。")
    if args.public:
        print("币安公开时间接口正常，未读取凭证。")
        return
    report(request(pair, timestamp))


if __name__ == "__main__":
    try:
        main()
    except CheckError as exc:
        sys.exit(str(exc))
    except (OSError, http.client.HTTPException, ValueError, KeyError, EOFError, getpass.GetPassWarning) as exc:
        sys.exit("检查失败，未输出敏感信息：" + type(exc).__name__)

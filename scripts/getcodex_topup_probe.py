#!/usr/bin/env python3
"""GetCodex Plus 充值开单和 USDT 报价探测。仅创建充值单，无转账功能。"""
import argparse
import hashlib
import ipaddress
import json
import os
import re
import socket
import stat
import sys
import tempfile
import time
import uuid
from decimal import Decimal
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

HOME = Path.home() / ".config" / "lexcard"
KEY = HOME / "getcodex.key"
API = "https://getcodex.plus/api/v1"
NETWORKS = {
    "BEP20": r"BEP[ -]?20|BSC|BNB Smart Chain|币安智能链",
    "Polygon": r"Polygon|Matic|多边形",
    "TRC20": r"TRC[ -]?20|Tron|波场",
    "ERC20": r"ERC[ -]?20|Ethereum|以太坊",
    "Arbitrum": r"Arbitrum(?: One)?",
    "Solana": r"Solana|SPL",
}
ADDRESS = r"(?<![A-Za-z0-9])(?:0x[0-9a-fA-F]{40}|T[1-9A-HJ-NP-Za-km-z]{33})(?![A-Za-z0-9])"
NUMBER = r"[0-9]+(?:\.[0-9]+)?"
AMOUNT = re.compile(
    rf"(?<![a-z0-9.,+-])({NUMBER})\s*USDT(?![a-z0-9])"
    rf"|(?<![a-z0-9])USDT\s*[:：]\s*({NUMBER})(?![\d.,])", re.I)
# Clash Verge uses these benchmarking ranges for DNS aliases on this host.
PROXY_RANGES = (ipaddress.ip_network("198.18.0.0/15"), ipaddress.ip_network("2001:2::/48"))


class ProbeError(Exception):
    pass


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def read_key():
    if not KEY.exists() or not KEY.stat().st_size:
        raise ProbeError(f"请把 mbk_ 开头的个人 API Key 单独写入一行：{KEY}")
    mode = KEY.lstat().st_mode
    if not stat.S_ISREG(mode) or mode & 0o077:
        raise ProbeError(f"请使用普通密钥文件，权限设为 600：{KEY}")
    return validate_key(KEY.read_text())


def validate_key(raw):
    key = raw.strip()
    if not re.fullmatch(r"mbk_[!-~]+", key):
        raise ProbeError("密钥格式不正确，请只填写一行原始 mbk_ 密钥。")
    return key


def api(key, path, intent=None):
    headers = {
        "Authorization": "Bearer " + key,
        "Accept": "application/json",
        "User-Agent": "Lexcard-GetCodex-Topup-Probe/1.0",
    }
    data = None
    if intent:
        headers["Idempotency-Key"] = intent["idempotency"]
        headers["Content-Type"] = "application/json"
        data = json.dumps(intent["body"]).encode()
    request = Request(API + path, data=data, headers=headers)
    try:
        with build_opener(NoRedirect()).open(request, timeout=20) as response:
            result = json.load(response)
    except HTTPError as exc:
        try:
            code = json.load(exc).get("code", "")
        except (ValueError, AttributeError):
            code = ""
        if not re.fullmatch(r"[\w.-]{1,80}", str(code)) or "mbk_" in str(code):
            code = ""
        raise ProbeError(f"GetCodex {path} 返回 HTTP {exc.code} {code}") from None
    except (URLError, OSError, ValueError):
        raise ProbeError(f"GetCodex {path} 网络异常或响应格式错误。") from None
    if not isinstance(result, dict):
        raise ProbeError("API 返回格式不符。")
    return result


def save(path, data):
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as tmp:
        json.dump(data, tmp)
        tmp.flush()
        os.fsync(tmp.fileno())
    os.replace(tmp.name, path)


def topup(key, args):
    import fcntl

    folder = HOME / "getcodex-probes"
    folder.mkdir(mode=0o700, exist_ok=True)
    path = folder / (args.case + ".json")
    owner = hashlib.sha256(key.encode()).hexdigest()
    with (folder / (args.case + ".lock")).open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if path.exists():
            intent = json.loads(path.read_text())
            if intent["owner"] != owner:
                raise ProbeError("此测试编号已绑定另一把密钥。")
            if args.create:
                raise ProbeError("此编号已使用。请用 --resume 恢复同一单。")
        else:
            if not args.create:
                raise ProbeError("没有该编号的测试记录。")
            body = {"amountMinor": args.create}
            if args.provider:
                body["provider"] = args.provider
            intent = {"owner": owner, "idempotency": str(uuid.uuid4()), "body": body}
            save(path, intent)
        if not intent.get("checkoutUrl") and not intent.get("credited"):
            result = api(key, "/topups", intent)
            order_id = result.get("id")
            if not order_id or not isinstance(result.get("credited"), bool):
                raise ProbeError("开单响应缺少 id 或 credited。")
            if intent.get("id", order_id) != order_id:
                raise ProbeError("相同幂等键返回了不同订单，已停止。")
            intent.update(id=order_id, checkoutUrl=result.get("checkoutUrl"), credited=result["credited"])
            save(path, intent)
        print("充值单", intent["id"], "基础币种最小单位", intent["body"]["amountMinor"], flush=True)
        if intent["credited"]:
            raise ProbeError("这张充值单已入账。")
        if not intent["checkoutUrl"]:
            raise ProbeError("充值单尚无 checkoutUrl，请稍后用 --resume 查询同一请求。")
        return intent["checkoutUrl"]


def quote(text):
    networks = [name for name, pattern in NETWORKS.items()
                if re.search(rf"(?<![a-z0-9])(?:{pattern})(?![a-z0-9])", text, re.I)]
    if len(networks) != 1:
        return None
    network = networks[0]
    addresses = set(re.findall(ADDRESS, text))
    if network == "Solana":
        addresses = set(re.findall(r"\b[1-9A-HJ-NP-Za-km-z]{32,44}\b", text))
    amounts = {Decimal(a or b) for a, b in AMOUNT.findall(text)}
    if len(addresses) != 1 or len(amounts) != 1:
        return None
    address = addresses.pop()
    amount = amounts.pop()
    if network == "TRC20" and not address.startswith("T"):
        return None
    if network not in ("TRC20", "Solana") and not address.startswith("0x"):
        return None
    # GM Pay renders this help link after the initial waiting screen has loaded.
    status_text = re.sub(r"(?im)^\s*Paid but not confirmed\?\s*$", "", text)
    if amount <= 0 or re.search(r"已过期|支付成功|订单已取消|\b(?:expired|paid|cancell?ed|payment successful)\b", status_text, re.I):
        return None
    return {"asset": "USDT", "network": network, "address": address, "amount": format(amount, "f")}


def bsc_selector(text):
    selectors = (
        ("确认支付", r"选择支付网络和币种\s+网络\s+BSC\s+币种\s+USDT\s+合约地址\s+确认支付"),
        ("Confirm payment", r"Select payment network and asset\s+NETWORK\s+BSC\s+CURRENCY\s+USDT\s+Contract Address\s+Confirm payment"),
    )
    if re.search(r"收款地址|已过期|已取消|支付成功|应付金额|expired|cancelled|payment successful|receiving address|amount due", text, re.I):
        return None
    matches = [name for name, pattern in selectors if re.search(pattern, text)]
    return matches[0] if len(matches) == 1 else None


def checkout(url, headed, seconds, confirm_bsc=False):
    from playwright.sync_api import Error, sync_playwright

    parsed = urlsplit(url)
    if parsed.scheme != "https" or not parsed.hostname or parsed.username or parsed.password:
        raise ProbeError("checkoutUrl 不是有效的 HTTPS 收银台链接。")
    addresses = socket.getaddrinfo(parsed.hostname, 443, type=socket.SOCK_STREAM)
    for row in addresses:
        ip = ipaddress.ip_address(row[4][0])
        if not ip.is_global and not any(ip in subnet for subnet in PROXY_RANGES):
            raise ProbeError("收银台解析到非公网地址，请检查 DNS 或本地代理。")
    print("收银台域名", parsed.hostname, flush=True)
    require_gmpay = confirm_bsc
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(headless=not headed, chromium_sandbox=True)
        try:
            page = browser.new_page(accept_downloads=False)
            if parsed.hostname == "gmpay.getcodex.plus":
                # GM Pay loads many JS chunks at once and can return HTTP 429.
                def pace(route):
                    if route.request.resource_type == "script":
                        time.sleep(0.22)
                    route.continue_()

                page.route("**/*", pace)
            page.goto(url, wait_until="domcontentloaded", timeout=55000)
            deadline = time.monotonic() + seconds
            previous = None
            while time.monotonic() < deadline:
                visible = []
                for frame in page.frames:
                    try:
                        visible.append(frame.locator("body").inner_text(timeout=1000))
                        visible.extend(frame.locator("input[readonly]:visible").evaluate_all(
                            "(inputs) => inputs.map(input => input.value)"))
                    except Error:
                        continue
                text = "\n".join(visible)
                button = bsc_selector(text)
                if (confirm_bsc and parsed.netloc == "gmpay.getcodex.plus"
                        and page.url.startswith("https://gmpay.getcodex.plus/")
                        and len(page.frames) == 1 and button):
                    confirm_bsc = False
                    page.get_by_role("button", name=button, exact=True).click(timeout=4000)
                    page.wait_for_timeout(1000)
                    continue
                candidate = quote(text)
                if candidate and candidate == previous:
                    if require_gmpay and (len(page.frames) != 1 or not page.url.startswith("https://gmpay.getcodex.plus/")):
                        raise ProbeError("收银台来源发生变化。")
                    return candidate
                previous = candidate
                page.wait_for_timeout(1000)
        except Error:
            raise ProbeError("收银台加载失败，请用 --resume --headed 查看。") from None
        finally:
            browser.close()
    raise ProbeError("未读到唯一的 USDT 金额、网络和完整地址。请用 --resume --headed 查看收银台并选择网络。")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--create", metavar="MINOR", help="真实创建待支付单，金额为基础币种最小单位整数")
    modes.add_argument("--resume", action="store_true", help="复用已保存的收银台，开单结果未知时复用原幂等键")
    modes.add_argument("--wallet", action="store_true", help="只读查询钱包币种和可用余额")
    parser.add_argument("--case", default="first", help="测试编号，默认 first，创建另一单需换编号")
    parser.add_argument("--provider", help="供应商确认的支付提供方标识，默认省略")
    parser.add_argument("--headed", action="store_true", help="显示收银台，可手动选择 USDT 网络")
    parser.add_argument("--confirm-bsc", action="store_true",
                        help="仅在 GM Pay 默认选中 BSC 和 USDT 时确认网络选择以生成报价，无转账操作")
    parser.add_argument("--timeout", type=int, default=45, help="等待报价的秒数")
    args = parser.parse_args()
    if not re.fullmatch(r"[a-zA-Z0-9_-]{1,64}", args.case) or args.timeout <= 0:
        parser.error("测试编号或超时时间有误")
    if args.create is not None and not re.fullmatch(r"[1-9][0-9]*", args.create):
        parser.error("金额应为正整数最小货币单位")
    if args.provider and not args.create:
        parser.error("--provider 只能在创建时指定")
    key = read_key()
    if args.wallet:
        wallet = api(key, "/wallet")
        print("钱包币种", wallet["currency"], "可用余额（最小单位）", wallet["available"])
        return
    if not args.create and not args.resume:
        print("密钥文件格式正确。使用 --wallet 验证权限，--create 创建待支付单。")
        return
    from playwright.sync_api import Error
    try:
        url = topup(key, args)
        result = checkout(url, args.headed, args.timeout, args.confirm_bsc)
        print(json.dumps(result, ensure_ascii=False, indent=2))
    except Error:
        raise ProbeError("浏览器启动失败，请检查 Playwright Chromium 和系统沙箱支持。") from None


if __name__ == "__main__":
    try:
        main()
    except (ProbeError, OSError, ValueError, KeyError, ImportError) as exc:
        print(exc if isinstance(exc, ProbeError) else f"无法完成检查：{type(exc).__name__}", file=sys.stderr)
        if "--create" in sys.argv or "--resume" in sys.argv:
            print("若已提交开单，请使用原测试编号和 --resume 恢复。", file=sys.stderr)
        sys.exit(1)

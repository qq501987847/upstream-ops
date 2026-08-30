#!/usr/bin/env python3
"""Mint Cloudflare Turnstile token via Playwright + CloakBrowser binary.

Adapted from Grok-Register for UpstreamOps self-hosted captcha:
  playwright.chromium.launch(executable_path=find_chrome(), ...)

Usage:
  turnstile_mint.py --site-key KEY --url URL [--proxy URL] [--chrome PATH]
                    [--cookie 'a=b; c=d'] [--ua UA] [--timeout 90]
                    [--mode offscreen|headless|auto]

Prints only the token to stdout on success; errors to stderr, exit 1.
"""
from __future__ import annotations

import argparse
import asyncio
import glob
import os
import sys
import time
from urllib.parse import urlparse


def find_chrome() -> str:
    env = (os.environ.get("CHROME_PATH") or "").strip()
    if env and os.path.exists(env):
        return env
    homes = []
    h = os.path.expanduser("~")
    if h:
        homes.append(h)
    homes.extend(["/root", "/home/wei", "/home/charles"])
    matches: list[str] = []
    for home in homes:
        base = os.path.join(home, ".cloakbrowser")
        matches.extend(glob.glob(os.path.join(base, "chromium-*/chrome")))
        matches.extend(
            glob.glob(
                os.path.join(
                    base,
                    "chromium-*/Chromium.app/Contents/MacOS/Chromium",
                )
            )
        )
    if matches:
        return sorted(matches)[-1]
    for p in (
        "/usr/bin/google-chrome",
        "/usr/bin/google-chrome-stable",
        "/usr/bin/chromium",
        "/usr/bin/chromium-browser",
        "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    ):
        if os.path.exists(p):
            return p
    return ""


def cookie_domain_from_url(page_url: str) -> str:
    try:
        host = (urlparse(page_url).hostname or "").strip().lower()
    except Exception:
        host = ""
    if not host:
        return ""
    parts = host.split(".")
    if len(parts) >= 2:
        return "." + ".".join(parts[-2:])
    return host


def parse_cookie_header(raw: str, page_url: str = "") -> list[dict]:
    domain = cookie_domain_from_url(page_url)
    out: list[dict] = []
    for part in (raw or "").split(";"):
        part = part.strip()
        if not part or "=" not in part:
            continue
        name, val = part.split("=", 1)
        name, val = name.strip(), val.strip()
        if not name:
            continue
        item: dict = {
            "name": name,
            "value": val,
            "path": "/",
        }
        if domain:
            item["domain"] = domain
        elif page_url:
            item["url"] = page_url
        out.append(item)
    return out


def has_display() -> bool:
    return bool(
        (os.environ.get("DISPLAY") or "").strip()
        or (os.environ.get("WAYLAND_DISPLAY") or "").strip()
    )


def resolve_launch_mode(mode: str) -> tuple[str, bool]:
    """Return (label, headless).

    offscreen prefers headed+window off-screen when a display exists (incl. Xvfb).
    On bare Linux servers without DISPLAY, fall back to headless so launch works
    (may be weaker vs Turnstile; install xvfb and re-run with DISPLAY for offscreen).
    """
    mode = (mode or "offscreen").strip().lower()
    if mode in ("", "auto"):
        mode = "offscreen"
    if mode == "headless":
        return "headless", True
    if has_display():
        return "offscreen", False
    print(
        "warn: TURNSTILE_MODE=offscreen but no $DISPLAY; "
        "using headless fallback. For true offscreen on servers: "
        "apt install xvfb && (export DISPLAY=:99; Xvfb :99 -screen 0 1280x720x24 &) "
        "or: xvfb-run -a grok start ...",
        file=sys.stderr,
    )
    return "headless-no-display", True


def launch_args(label: str) -> list[str]:
    args = [
        "--no-sandbox",
        "--disable-blink-features=AutomationControlled",
        "--no-first-run",
        "--no-default-browser-check",
        "--disable-infobars",
        "--disable-dev-shm-usage",
        "--mute-audio",
        "--disable-gpu",
        "--disable-background-networking",
        "--disable-background-timer-throttling",
        "--disable-renderer-backgrounding",
        "--disable-hang-monitor",
        "--disable-ipc-flooding-protection",
        "--disable-popup-blocking",
        "--noerrdialogs",
        "--hide-scrollbars",
        "--password-store=basic",
        "--use-mock-keychain",
    ]
    # offscreen: headed browser moved off-screen (true headless often gets Turnstile 600010)
    if label == "offscreen":
        args.extend(
            [
                "--window-position=-32000,-32000",
                "--window-size=800,600",
                "--start-minimized",
            ]
        )
    return args


async def mint(
    site_key: str,
    page_url: str,
    proxy: str,
    chrome: str,
    cookies: list[dict],
    timeout: float,
    ua: str,
    mode: str = "offscreen",
) -> str:
    from playwright.async_api import async_playwright

    label, use_headless = resolve_launch_mode(mode)

    launch: dict = {
        "executable_path": chrome,
        "headless": use_headless,
        "args": launch_args(label),
    }
    if proxy:
        # Playwright accepts {"server": "http://..."}
        launch["proxy"] = {"server": proxy}

    async with async_playwright() as pw:
        browser = await pw.chromium.launch(**launch)
        try:
            ctx_kwargs: dict = {"viewport": {"width": 800, "height": 600}}
            if ua:
                ctx_kwargs["user_agent"] = ua
            context = await browser.new_context(**ctx_kwargs)
            await context.add_init_script(
                'Object.defineProperty(navigator,"webdriver",{get:()=>undefined})'
            )
            if cookies:
                for c in cookies:
                    try:
                        payload = {
                            "name": c["name"],
                            "value": c["value"],
                            "path": c.get("path") or "/",
                        }
                        if c.get("domain"):
                            payload["domain"] = c["domain"]
                        elif c.get("url"):
                            payload["url"] = c["url"]
                        else:
                            payload["url"] = page_url
                        await context.add_cookies([payload])
                    except Exception:
                        try:
                            await context.add_cookies(
                                [
                                    {
                                        "name": c["name"],
                                        "value": c["value"],
                                        "url": page_url,
                                        "path": "/",
                                    }
                                ]
                            )
                        except Exception:
                            pass

            page = await context.new_page()
            nav_ms = min(35000, max(8000, int(timeout * 1000 * 0.4)))
            await page.goto(page_url, timeout=nav_ms, wait_until="domcontentloaded")
            await page.wait_for_timeout(800)

            # Exact inject from grok_register/register.py _inject_turnstile_widget
            inject = (
                "var d=document.createElement('div');"
                "d.className='cf-turnstile';"
                f"d.setAttribute('data-sitekey','{site_key}');"
                "d.style.cssText='position:fixed;top:10px;left:10px;z-index:99999;"
                "background:white;padding:12px;border:2px solid red;border-radius:6px;"
                "width:300px;height:70px';"
                "document.body.appendChild(d);"
                "function __r(){"
                "window.turnstile&&window.turnstile.render(d,{"
                f"sitekey:'{site_key}',"
                "callback:function(t){"
                'var i=document.querySelector(\'input[name="cf-turnstile-response"]\');'
                "if(!i){i=document.createElement('input');i.type='hidden';"
                "i.name='cf-turnstile-response';document.body.appendChild(i);}"
                "i.value=t;"
                "}})}"
                "if(window.turnstile){__r()}"
                "else{var s=document.createElement('script');"
                "s.src='https://challenges.cloudflare.com/turnstile/v0/api.js';"
                "s.onload=function(){setTimeout(__r,1000)};"
                "document.head.appendChild(s);}"
            )
            await page.evaluate(inject)

            initial_ms = int(os.environ.get("SOLVER_INITIAL_WAIT_MS", "500") or "500")
            await page.wait_for_timeout(max(0, initial_ms))

            async def read_token() -> str:
                try:
                    return await page.evaluate(
                        'document.querySelector(\'input[name="cf-turnstile-response"]\')?.value||""'
                    )
                except Exception:
                    return ""

            for _ in range(2):
                t = await read_token()
                if t and len(t) > 10:
                    return t
                await page.wait_for_timeout(800)

            async def click_center() -> None:
                box = await page.evaluate(
                    """() => {
                    const e = document.querySelector('.cf-turnstile');
                    if (!e) return null;
                    const r = e.getBoundingClientRect();
                    return {x: r.left + r.width / 2, y: r.top + r.height / 2};
                }"""
                )
                if not box:
                    return
                x, y = float(box["x"]), float(box["y"])
                await page.mouse.move(max(0, x - 25), max(0, y - 8))
                await page.mouse.move(x, y, steps=8)
                await page.mouse.down()
                await asyncio.sleep(0.05)
                await page.mouse.up()

            retries = int(os.environ.get("SOLVER_MOUSE_CLICK_RETRIES", "3") or "3")
            interval = int(os.environ.get("SOLVER_MOUSE_CLICK_INTERVAL_MS", "600") or "600")
            for i in range(max(0, retries)):
                t = await read_token()
                if t and len(t) > 10:
                    return t
                try:
                    await click_center()
                except Exception:
                    pass
                if i + 1 < retries:
                    await page.wait_for_timeout(max(50, interval))

            poll_ms = int(os.environ.get("SOLVER_POLL_INTERVAL_MS", "500") or "500")
            attempts = int(os.environ.get("SOLVER_POLL_ATTEMPTS", "100") or "100")
            deadline = time.time() + timeout
            for i in range(max(1, attempts)):
                if time.time() > deadline:
                    break
                await page.wait_for_timeout(max(50, poll_ms))
                t = await read_token()
                if t and len(t) > 10:
                    return t
                if i > 0 and i % 20 == 0:
                    try:
                        await click_center()
                    except Exception:
                        pass

            try:
                diag = await page.evaluate(
                    """() => {
                    const ifr=[...document.querySelectorAll('iframe')].filter(f=>{
                      const s=f.src||'';
                      return s.includes('turnstile')||s.includes('challenges.cloudflare.com');
                    }).length;
                    return {
                      iframes: ifr,
                      all_ifr: document.querySelectorAll('iframe').length,
                      widget: !!document.querySelector('.cf-turnstile'),
                      turnstile: !!window.turnstile,
                      title: document.title||'',
                    };
                }"""
                )
                print(f"diag={diag}", file=sys.stderr)
            except Exception:
                pass
            raise RuntimeError("turnstile timeout (no token)")
        finally:
            await browser.close()


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--site-key", required=True)
    ap.add_argument("--url", required=True, help="page URL bound to the Turnstile site key")
    ap.add_argument("--proxy", default="")
    ap.add_argument("--chrome", default="")
    ap.add_argument("--cookie", default="")
    ap.add_argument("--ua", default="")
    ap.add_argument("--timeout", type=float, default=90)
    ap.add_argument(
        "--mode",
        default="offscreen",
        choices=("offscreen", "headless", "auto"),
        help="offscreen=headed off-display (default); headless=true headless (often blocked)",
    )
    args = ap.parse_args()

    chrome = args.chrome.strip() or find_chrome()
    if not chrome:
        print("chrome not found (install cloakbrowser or set CHROME_PATH)", file=sys.stderr)
        return 1
    cookies = parse_cookie_header(args.cookie, args.url)
    hard = max(35.0, float(args.timeout) + 20.0)

    async def _run() -> str:
        return await asyncio.wait_for(
            mint(
                site_key=args.site_key,
                page_url=args.url,
                proxy=args.proxy.strip(),
                chrome=chrome,
                cookies=cookies,
                timeout=args.timeout,
                ua=args.ua.strip(),
                mode=args.mode,
            ),
            timeout=hard,
        )

    try:
        token = asyncio.run(_run())
    except asyncio.TimeoutError:
        print(f"mint hard timeout ({hard:.0f}s) / browser stuck", file=sys.stderr)
        return 1
    except Exception as exc:
        print(f"{type(exc).__name__}: {exc}", file=sys.stderr)
        return 1
    if not token or len(token) <= 10:
        print("empty token", file=sys.stderr)
        return 1
    sys.stdout.write(token)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

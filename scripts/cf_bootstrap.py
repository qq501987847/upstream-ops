#!/usr/bin/env python3
"""CloakBrowser bootstrap: pass Cloudflare edge + fetch sitekey + optional Turnstile mint.

Used by UpstreamOps when plain resty gets 403 "Just a moment...".

One browser session does:
  1) open site URL, wait until CF challenge clears
  2) fetch settings/status JSON (in-page fetch keeps cookies)
  3) optionally mint Turnstile token (same inject path as turnstile_mint.py)
  4) print one JSON line to stdout:
     {"ok":true,"site_key":"...","token":"...","cookies":"...","user_agent":"...","turnstile_enabled":true}

Usage:
  cf_bootstrap.py --url https://upstream.example \\
    --settings-url https://upstream.example/api/v1/settings/public \\
    [--site-key KEY] [--solve-turnstile] [--proxy URL] [--mode offscreen] \\
    [--ignore-https-errors]

Prefer cloakbrowser.launch_async (stealth patches). Falls back to raw Playwright
+ cloakbrowser chromium binary if cloakbrowser package is unavailable.
"""
from __future__ import annotations

import argparse
import asyncio
import glob
import json
import os
import sys
import time
from typing import Any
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
    ):
        if os.path.exists(p):
            return p
    return ""


def has_display() -> bool:
    return bool(
        (os.environ.get("DISPLAY") or "").strip()
        or (os.environ.get("WAYLAND_DISPLAY") or "").strip()
    )


def resolve_launch_mode(mode: str) -> tuple[str, bool]:
    """Return (label, headless).

    offscreen: headed under real/Xvfb display (needed for CF managed challenge).
    headless: true headless (often fails managed challenge).
    """
    mode = (mode or "offscreen").strip().lower()
    if mode in ("", "auto"):
        mode = "offscreen"
    if mode == "headless":
        return "headless", True
    if has_display():
        # Headed on Xvfb/DISPLAY — CF JS challenge needs a real rendering path.
        return "offscreen", False
    print(
        "warn: offscreen but no $DISPLAY; using headless. Prefer xvfb-run.",
        file=sys.stderr,
    )
    return "headless-no-display", True


def is_challenge_html(text: str) -> bool:
    low = (text or "").lower()
    markers = (
        "just a moment",
        "cf-browser-verification",
        "challenge-platform",
        "cdn-cgi/challenge",
        "checking your browser",
        "enable javascript and cookies to continue",
        "attention required! | cloudflare",
        "cf-mitigated",
        "verify you are human",
        "needs to review the security of your connection",
    )
    return any(m in low for m in markers)


def extract_site_key(payload: Any) -> tuple[str, bool | None]:
    """Return (site_key, turnstile_enabled_or_None)."""
    if payload is None:
        return "", None
    if isinstance(payload, str):
        try:
            payload = json.loads(payload)
        except Exception:
            return "", None
    if not isinstance(payload, dict):
        return "", None

    data = payload.get("data") if isinstance(payload.get("data"), dict) else payload
    if not isinstance(data, dict):
        data = payload

    enabled: bool | None = None
    for k in ("turnstile_enabled", "turnstile_check", "TurnstileCheck", "turnstileEnabled"):
        if k in data:
            enabled = bool(data.get(k))
            break
        if k in payload:
            enabled = bool(payload.get(k))
            break

    key = ""
    for k in (
        "turnstile_site_key",
        "turnstileSiteKey",
        "site_key",
        "sitekey",
        "TurnstileSiteKey",
    ):
        v = data.get(k) if isinstance(data, dict) else None
        if v is None and isinstance(payload, dict):
            v = payload.get(k)
        if v is not None and str(v).strip():
            key = str(v).strip()
            break
    return key, enabled


async def page_has_cf_clearance(context, page_url: str) -> bool:
    try:
        host = (urlparse(page_url).hostname or "").lower()
    except Exception:
        host = ""
    try:
        cookies = await context.cookies()
    except Exception:
        return False
    for c in cookies:
        name = str(c.get("name") or "")
        if name != "cf_clearance":
            continue
        val = str(c.get("value") or "")
        if not val:
            continue
        if not host:
            return True
        dom = str(c.get("domain") or "").lstrip(".").lower()
        if not dom or host == dom or host.endswith("." + dom) or dom.endswith(host):
            return True
    return False


async def _human_click(page, x: float, y: float) -> None:
    """Move then click like a person (CF watches pointer path)."""
    try:
        await page.mouse.move(max(0, x - 40), max(0, y - 18), steps=4)
        await page.mouse.move(x, y, steps=10)
        await asyncio.sleep(0.05 + 0.04 * (time.time() % 1))
        await page.mouse.down()
        await asyncio.sleep(0.06)
        await page.mouse.up()
    except Exception:
        try:
            await page.mouse.click(x, y)
        except Exception:
            pass


async def find_cf_widget_box(page) -> dict[str, float] | None:
    """Locate the CF 'Verify you are human' card host.

    On api.aijws.com the interactive widget is NOT a normal DOM iframe we can
    query — it paints inside a mid-page host div next to
    input#cf-chl-widget-*_response. Click the LEFT side of that host.
    """
    try:
        box = await page.evaluate(
            """() => {
              const pick = (el) => {
                if (!el || !el.getBoundingClientRect) return null;
                const r = el.getBoundingClientRect();
                if (r.width < 80 || r.height < 40) return null;
                return {x:r.x, y:r.y, w:r.width, h:r.height};
              };
              // 1) hidden turnstile/challenge response input → climb to card-sized host
              const inp = document.querySelector(
                'input[id^="cf-chl-widget-"][id$="_response"], input[name="cf-turnstile-response"]'
              );
              let el = inp && inp.parentElement;
              while (el && el !== document.body) {
                const r = el.getBoundingClientRect();
                if (r.width >= 200 && r.height >= 50 && r.height <= 130 && r.y > 40) {
                  return {x:r.x, y:r.y, w:r.width, h:r.height, via:'input-host'};
                }
                el = el.parentElement;
              }
              // 2) compact card (~300x65)
              for (const d of document.querySelectorAll('div')) {
                const r = d.getBoundingClientRect();
                if (r.width >= 240 && r.width <= 420 && r.height >= 55 && r.height <= 90
                    && r.y > 120 && r.y < 700) {
                  return {x:r.x, y:r.y, w:r.width, h:r.height, via:'card'};
                }
              }
              // 3) wide mid-page host (api.aijws.com uses ~896x70 under the H2)
              for (const d of document.querySelectorAll('div')) {
                const r = d.getBoundingClientRect();
                if (r.width >= 600 && r.height >= 55 && r.height <= 100
                    && r.y > 180 && r.y < 560) {
                  return {x:r.x, y:r.y, w:r.width, h:r.height, via:'wide'};
                }
              }
              // 4) visible iframes (some CF variants)
              for (const f of document.querySelectorAll('iframe')) {
                const r = f.getBoundingClientRect();
                const src = f.src || '';
                if (r.width >= 80 && r.height >= 40 && (
                    src.includes('challenges.cloudflare') || src.includes('turnstile')
                    || src.includes('challenge-platform') || r.height <= 100
                )) {
                  return {x:r.x, y:r.y, w:r.width, h:r.height, via:'iframe'};
                }
              }
              return null;
            }"""
        )
    except Exception:
        return None
    if not box or not isinstance(box, dict):
        return None
    try:
        return {
            "x": float(box["x"]),
            "y": float(box["y"]),
            "w": float(box["w"]),
            "h": float(box["h"]),
        }
    except Exception:
        return None


async def click_cf_verify_checkbox(page, attempt: int = 0) -> bool:
    """Click CF 'Verify you are human' checkbox by host coordinates.

    Cross-origin widget: click left side of the host box. Empirically on
    api.aijws.com dx≈45 of the wide host hits the checkbox.
    """
    box = await find_cf_widget_box(page)
    if not box:
        return False

    # Prefer offsets that hit the square checkbox (left of the card).
    # Rotate across attempts so repeated nudges cover the hitbox.
    offsets = (45, 28, 35, 55, 22, 70, 90, 110, 18, 40)
    dx = offsets[attempt % len(offsets)]
    if box["w"] < 200:
        dx = min(dx, max(12.0, box["w"] * 0.15))
    x = box["x"] + dx
    y = box["y"] + box["h"] / 2.0
    print(
        f"info: click CF verify host "
        f"box=({box['x']:.0f},{box['y']:.0f},{box['w']:.0f}x{box['h']:.0f}) "
        f"dx={dx:.0f} at=({x:.0f},{y:.0f}) attempt={attempt}",
        file=sys.stderr,
    )
    await _human_click(page, x, y)
    return True


async def try_nudge_challenge(page, attempt: int = 0) -> bool:
    """Try to complete interactive CF checkbox; return True if a click was sent."""
    clicked = await click_cf_verify_checkbox(page, attempt=attempt)
    if clicked:
        return True
    # Mild wander so challenge JS sees pointer activity even before widget mounts.
    try:
        await page.mouse.move(140, 180, steps=5)
        await page.mouse.move(320, 260, steps=8)
    except Exception:
        pass
    return False


async def wait_cf_clear(page, context, page_url: str, timeout: float) -> None:
    """Wait until CF interstitial is gone (title/body + optional cf_clearance)."""
    deadline = time.time() + max(5.0, timeout)
    last_title = ""
    last_snip = ""
    reloaded = False
    clicks = 0
    poll = 0
    # Widget paints a few seconds after orchestrate script runs.
    first_click_after = time.time() + 2.0
    post_clearance_reload = False

    while time.time() < deadline:
        poll += 1
        try:
            title = (await page.title()) or ""
            last_title = title
        except Exception:
            title = last_title

        content = ""
        try:
            content = await page.content()
            last_snip = content[:600]
        except Exception:
            content = last_snip

        challenge = is_challenge_html(title) or is_challenge_html(content[:5000])
        body_low = ""
        try:
            body_low = ((await page.inner_text("body")) or "").lower()
        except Exception:
            pass
        # Widget may not expose "Verify you are human" to innerText (cross-origin
        # paint); host div + performing security verification is enough.
        widget = await find_cf_widget_box(page)
        needs_click = widget is not None or (
            "verify you are human" in body_low
            or "确认您是真人" in body_low
            or "performing security verification" in body_low
        )
        has_clearance = await page_has_cf_clearance(context, page_url)

        if not challenge and not needs_click:
            if content.strip() or title.strip():
                return

        # Clearance cookie is a strong signal; wait for interstitial to actually drop.
        if has_clearance:
            # CF often needs 1–3s after minting clearance before it navigates away.
            for _ in range(6):
                await page.wait_for_timeout(700)
                try:
                    title2 = (await page.title()) or ""
                    body2 = await page.content()
                    body_txt2 = ((await page.inner_text("body")) or "")[:400]
                except Exception:
                    title2, body2, body_txt2 = title, content, ""
                still = is_challenge_html(title2) or is_challenge_html(body2[:5000])
                still = still or is_challenge_html(body_txt2)
                if not still:
                    print("info: CF cleared (no challenge markup)", file=sys.stderr)
                    return
            if not post_clearance_reload:
                post_clearance_reload = True
                print(
                    "info: cf_clearance set; reloading to drop interstitial",
                    file=sys.stderr,
                )
                try:
                    await page.goto(
                        page_url, wait_until="domcontentloaded", timeout=30000
                    )
                except Exception:
                    try:
                        await page.reload(wait_until="domcontentloaded", timeout=30000)
                    except Exception:
                        pass
                await page.wait_for_timeout(1500)
                try:
                    title3 = (await page.title()) or ""
                    body3 = await page.content()
                except Exception:
                    title3, body3 = title, content
                if not is_challenge_html(title3) and not is_challenge_html(body3[:5000]):
                    print("info: CF cleared after reload", file=sys.stderr)
                    return
                # Clearance present but page still interstitial — keep clicking /
                # waiting rather than falsely succeeding (settings fetch would fail).
                print(
                    "info: still challenged after clearance reload; keep waiting",
                    file=sys.stderr,
                )
                continue

        # Click the checkbox once the widget host is present.
        if (challenge or needs_click) and time.time() >= first_click_after and clicks < 24:
            if clicks < 6 or poll % 2 == 0:
                if await try_nudge_challenge(page, attempt=clicks):
                    clicks += 1
                    # Give CF time to mint cf_clearance after a hit.
                    await page.wait_for_timeout(2000)
                    continue

        remaining = deadline - time.time()
        if challenge and not reloaded and remaining < timeout * 0.35 and clicks >= 4:
            reloaded = True
            clicks = 0
            first_click_after = time.time() + 2.0
            try:
                await page.reload(wait_until="domcontentloaded", timeout=30000)
            except Exception:
                pass

        await page.wait_for_timeout(600)

    raise RuntimeError(
        "cloudflare challenge timeout (Just a moment); "
        f"title={last_title!r} snip={last_snip[:180]!r}"
    )


async def fetch_json_in_page(page, url: str) -> tuple[int, str]:
    """Fetch URL with page cookies via in-page fetch (same origin / credentials)."""
    result = await page.evaluate(
        """async (url) => {
          try {
            const r = await fetch(url, {
              method: 'GET',
              credentials: 'include',
              headers: { 'Accept': 'application/json,text/plain,*/*' },
            });
            const text = await r.text();
            return { status: r.status, body: text };
          } catch (e) {
            return { status: 0, body: String(e) };
          }
        }""",
        url,
    )
    return int(result.get("status") or 0), str(result.get("body") or "")


async def mint_turnstile(page, site_key: str, timeout: float) -> str:
    sk = site_key.replace("\\", "\\\\").replace("'", "\\'")
    inject = (
        "var d=document.createElement('div');"
        "d.className='cf-turnstile';"
        f"d.setAttribute('data-sitekey','{sk}');"
        "d.style.cssText='position:fixed;top:10px;left:10px;z-index:99999;"
        "background:white;padding:12px;border:2px solid red;border-radius:6px;"
        "width:300px;height:70px';"
        "document.body.appendChild(d);"
        "function __r(){"
        "window.turnstile&&window.turnstile.render(d,{"
        f"sitekey:'{sk}',"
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
    await page.wait_for_timeout(500)

    async def read_token() -> str:
        try:
            return await page.evaluate(
                'document.querySelector(\'input[name="cf-turnstile-response"]\')?.value||""'
            )
        except Exception:
            return ""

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

    deadline = time.time() + timeout
    for i in range(120):
        if time.time() > deadline:
            break
        t = await read_token()
        if t and len(t) > 10:
            return t
        if i < 5 or i % 8 == 0:
            try:
                await click_center()
            except Exception:
                pass
        await page.wait_for_timeout(500)
    raise RuntimeError("turnstile timeout (no token)")


async def cookie_header(context, page_url: str) -> str:
    try:
        host = (urlparse(page_url).hostname or "").lower()
    except Exception:
        host = ""
    cookies = await context.cookies()

    def domain_score(dom: str) -> int:
        dom = (dom or "").lstrip(".").lower()
        if not host or not dom:
            return 0
        if host == dom:
            return 3
        if host.endswith("." + dom):
            return 2
        if dom.endswith(host):
            return 1
        return 0

    # name -> (score, "name=value"); higher score wins (prefer site cf_clearance
    # over challenges.cloudflare.com partition cookie).
    best: dict[str, tuple[int, str]] = {}
    for c in cookies:
        name = str(c.get("name") or "")
        val = str(c.get("value") or "")
        if not name:
            continue
        dom = str(c.get("domain") or "").lstrip(".")
        score = domain_score(dom)
        keep = False
        if name.startswith("cf_") or name in {"__cf_bm", "cf_clearance", "cf_chl_rc_ni"}:
            keep = True
            # Always keep CF cookies; score still prefers site domain.
            if score == 0 and "cloudflare" in dom:
                score = -1
        elif host and score > 0:
            keep = True
        elif not host:
            keep = True
        if not keep:
            continue
        prev = best.get(name)
        if prev is None or score > prev[0]:
            best[name] = (score, f"{name}={val}")
    # Stable-ish order: cf_clearance first, then other cf_*, then rest.
    ordered = sorted(
        best.values(),
        key=lambda t: (
            0 if t[1].startswith("cf_clearance=") else 1 if t[1].startswith("cf_") else 2,
            -t[0],
        ),
    )
    return "; ".join(p for _, p in ordered)


async def launch_browser(
    chrome: str,
    proxy: str,
    headless: bool,
    label: str,
    humanize: bool,
):
    """Prefer cloakbrowser.launch_async for fingerprint patches."""
    extra_args: list[str] = [
        "--no-sandbox",
        "--disable-dev-shm-usage",
        "--mute-audio",
    ]
    # Under Xvfb, keep a normal window size so CF challenge widgets render.
    if label == "offscreen" and not headless:
        extra_args.extend(
            [
                "--window-size=1280,800",
                "--window-position=0,0",
            ]
        )

    proxy_arg: str | dict | None = None
    if proxy:
        proxy_arg = proxy

    try:
        from cloakbrowser import launch_async  # type: ignore

        # stealth_args=True applies cloakbrowser fingerprint patches.
        # cloakbrowser resolves its patched binary via ensure_binary(); do not
        # pass executable_path (would clash with launch_async's fixed path).
        kwargs: dict[str, Any] = {
            "headless": headless,
            "proxy": proxy_arg,
            "args": extra_args,
            "stealth_args": True,
        }
        if humanize:
            kwargs["humanize"] = True
        browser = await launch_async(**kwargs)
        return browser, "cloakbrowser"
    except Exception as exc:
        print(f"warn: cloakbrowser.launch_async failed ({exc}); raw playwright", file=sys.stderr)

    from playwright.async_api import async_playwright

    # Keep playwright handle on browser for cleanup.
    pw = await async_playwright().start()
    launch: dict = {
        "headless": headless,
        "args": extra_args
        + [
            "--disable-blink-features=AutomationControlled",
            "--no-first-run",
            "--no-default-browser-check",
        ],
    }
    if chrome:
        launch["executable_path"] = chrome
    if proxy:
        launch["proxy"] = {"server": proxy}
    browser = await pw.chromium.launch(**launch)
    orig_close = browser.close

    async def _close():
        try:
            await orig_close()
        finally:
            await pw.stop()

    browser.close = _close  # type: ignore
    return browser, "playwright"


async def bootstrap(
    page_url: str,
    settings_url: str,
    site_key: str,
    solve_turnstile: bool,
    proxy: str,
    chrome: str,
    timeout: float,
    mode: str,
    ua: str,
    ignore_https_errors: bool,
    humanize: bool,
) -> dict[str, Any]:
    label, use_headless = resolve_launch_mode(mode)
    browser, engine = await launch_browser(
        chrome, proxy, use_headless, label, humanize=humanize
    )
    print(
        f"info: engine={engine} mode={label} headless={use_headless} "
        f"humanize={humanize} ignore_https={ignore_https_errors} proxy={bool(proxy)}",
        file=sys.stderr,
    )
    try:
        ctx_kwargs: dict[str, Any] = {
            "viewport": {"width": 1280, "height": 800},
            "ignore_https_errors": bool(ignore_https_errors),
            "locale": "en-US",
        }
        # Only override UA when it looks like a real browser. Custom app UAs
        # (upstream-ops/0.1) permanently fail CF managed challenge.
        if ua and "mozilla/" in ua.lower():
            ctx_kwargs["user_agent"] = ua
        elif ua:
            print(
                f"warn: ignoring non-browser UA for CF bootstrap: {ua[:60]!r}",
                file=sys.stderr,
            )
        # Prefer real window dimensions when headed (cloakbrowser patches no_viewport).
        if not use_headless:
            ctx_kwargs.pop("viewport", None)
            ctx_kwargs["no_viewport"] = True

        context = await browser.new_context(**ctx_kwargs)
        await context.add_init_script(
            'Object.defineProperty(navigator,"webdriver",{get:()=>undefined})'
        )
        page = await context.new_page()

        # Managed challenge often needs most of the budget (60–120s+).
        cf_budget = max(30.0, float(timeout) * 0.85)
        nav_ms = min(60000, max(20000, int(min(cf_budget, 60) * 1000)))

        await page.goto(page_url, timeout=nav_ms, wait_until="domcontentloaded")
        try:
            await wait_cf_clear(page, context, page_url, cf_budget)
        except RuntimeError as exc:
            # Enrich timeout with page diagnostics for operators.
            try:
                body_txt = (await page.inner_text("body"))[:240]
            except Exception:
                body_txt = ""
            tip = (
                " CF managed challenge stuck (no cf_clearance). "
                "Try: residential proxy (--proxy), longer --timeout, "
                "or export cf_clearance from a real browser. "
                "Do not use custom UA like upstream-ops/*."
            )
            raise RuntimeError(f"{exc}; body={body_txt!r}.{tip}") from exc

        status, body = 0, ""
        if settings_url:
            status, body = await fetch_json_in_page(page, settings_url)
            if status == 0 or is_challenge_html(body) or status in (403, 503, 429):
                await page.goto(settings_url, timeout=nav_ms, wait_until="domcontentloaded")
                await wait_cf_clear(page, context, settings_url, min(timeout, 60))
                try:
                    body = await page.inner_text("body")
                except Exception:
                    body = await page.content()
                if body and not is_challenge_html(body):
                    # Try parse as JSON if navigated to JSON endpoint
                    status = 200
                else:
                    status = 403
                    # one more in-page fetch after clearance
                    status2, body2 = await fetch_json_in_page(page, settings_url)
                    if status2 and not is_challenge_html(body2):
                        status, body = status2, body2

        parsed_key, enabled = extract_site_key(body)
        if site_key:
            parsed_key = site_key
        if enabled is False and not site_key:
            cookies = await cookie_header(context, page_url)
            final_ua = ua or await page.evaluate("navigator.userAgent")
            return {
                "ok": True,
                "site_key": "",
                "token": "",
                "cookies": cookies,
                "user_agent": final_ua,
                "turnstile_enabled": False,
                "settings_status": status,
            }

        token = ""
        if solve_turnstile:
            if not parsed_key:
                raise RuntimeError(
                    f"no site_key from settings (status={status}); "
                    f"body_prefix={body[:180]!r}"
                )
            if page.url.rstrip("/") != page_url.rstrip("/"):
                await page.goto(page_url, timeout=nav_ms, wait_until="domcontentloaded")
                await wait_cf_clear(page, context, page_url, min(timeout, 40))
            token = await mint_turnstile(page, parsed_key, min(timeout, 90))

        cookies = await cookie_header(context, page_url)
        final_ua = ua or await page.evaluate("navigator.userAgent")
        return {
            "ok": True,
            "site_key": parsed_key,
            "token": token,
            "cookies": cookies,
            "user_agent": final_ua,
            "turnstile_enabled": True if parsed_key else enabled,
            "settings_status": status,
        }
    finally:
        try:
            await browser.close()
        except Exception:
            pass


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", required=True, help="site origin / login page URL")
    ap.add_argument(
        "--settings-url",
        default="",
        help="public settings/status JSON URL to extract sitekey",
    )
    ap.add_argument("--site-key", default="", help="optional known sitekey (skip parse)")
    ap.add_argument(
        "--solve-turnstile",
        action="store_true",
        help="also mint Turnstile token after CF clear",
    )
    ap.add_argument("--proxy", default="")
    ap.add_argument("--chrome", default="")
    ap.add_argument("--ua", default="")
    ap.add_argument("--timeout", type=float, default=90)
    ap.add_argument(
        "--mode",
        default="offscreen",
        choices=("offscreen", "headless", "auto"),
    )
    ap.add_argument(
        "--ignore-https-errors",
        action="store_true",
        help="ignore TLS certificate errors (self-signed / IP HTTPS)",
    )
    ap.add_argument(
        "--humanize",
        action="store_true",
        default=False,
        help="cloakbrowser humanize layer (off by default; we do our own CF clicks)",
    )
    ap.add_argument(
        "--no-humanize",
        action="store_true",
        help="disable cloakbrowser humanize layer (default)",
    )
    args = ap.parse_args()

    chrome = args.chrome.strip() or find_chrome()
    # cloakbrowser.launch_async can resolve binary itself; chrome empty is ok then
    if not chrome:
        try:
            from cloakbrowser import ensure_binary  # type: ignore

            chrome = ensure_binary() or ""
        except Exception:
            chrome = ""
    if not chrome:
        print(
            json.dumps(
                {
                    "ok": False,
                    "error": "chrome not found (cloakbrowser install / CHROME_PATH)",
                }
            ),
            file=sys.stderr,
        )
        return 1

    hard = max(60.0, float(args.timeout) + 45.0)
    # humanize patches mouse and can miss CF checkbox coordinates; default off.
    humanize = bool(args.humanize) and not bool(args.no_humanize)

    async def _run() -> dict[str, Any]:
        return await asyncio.wait_for(
            bootstrap(
                page_url=args.url.strip(),
                settings_url=(args.settings_url or "").strip(),
                site_key=args.site_key.strip(),
                solve_turnstile=bool(args.solve_turnstile),
                proxy=args.proxy.strip(),
                chrome=chrome,
                timeout=float(args.timeout),
                mode=args.mode,
                ua=args.ua.strip(),
                ignore_https_errors=bool(args.ignore_https_errors),
                humanize=humanize,
            ),
            timeout=hard,
        )

    try:
        result = asyncio.run(_run())
    except Exception as exc:
        print(
            json.dumps({"ok": False, "error": f"{type(exc).__name__}: {exc}"}),
            file=sys.stderr,
        )
        return 1

    sys.stdout.write(json.dumps(result, ensure_ascii=False))
    sys.stdout.write("\n")
    return 0 if result.get("ok") else 1


if __name__ == "__main__":
    raise SystemExit(main())

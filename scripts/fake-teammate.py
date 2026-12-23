#!/usr/bin/env python3
"""A fake 队友 for testing 队伍 on the emulator (#135), using a controlled test user's short-lived
Polaris access token. It opens/fetches the Trail Echo account, joins by the 4-digit code or creates a
team, walks a line reporting positions, and says a few things in the 队伍对话.

The token is read from --token-file / STARS_POLARIS_TOKEN_FILE or POLARIS_ACCESS_TOKEN, or prompted
without echo. It is never taken on the command line or printed. When it expires or is rejected, the
script asks for a newly obtained short-lived token (Polaris access tokens last 10 minutes).

Usage: scripts/fake-teammate.py CODE [--client-version 10204] [--name 小李] [--lat 33.96 --lon 107.78]
           [--steps 60] [--every 5] [--stop-sharing-at 40] [--rename-at 20 --rename 老李] [--leave]
Without --create it joins team CODE; with --create (CODE ignored, pass -) it makes a team and prints its code."""
import argparse, base64, getpass, json, math, os, sys, time, urllib.error, urllib.request, uuid

p = argparse.ArgumentParser(description=__doc__.split("\n")[0], epilog=__doc__)
p.add_argument("code")
p.add_argument("--api", default=os.environ.get("STARS_API", "https://outdoor.starsdom.com:9443"))
p.add_argument("--client-version", "--version", dest="client_version", type=int,
               default=os.environ.get("STARS_CLIENT_VERSION", "1"),
               help="X-Client-Version: the test APK's versionCode (default: STARS_CLIENT_VERSION or 1)")
p.add_argument("--token-file", default=os.environ.get("STARS_POLARIS_TOKEN_FILE"),
               help="file holding the controlled test user's Polaris access token (default: STARS_POLARIS_TOKEN_FILE)")
p.add_argument("--device-id", default=os.environ.get("STARS_DEVICE_ID"), help="X-Device-Id (default: a per-run id)")
p.add_argument("--name", default="小李", help="the account's 昵称, set on login")
p.add_argument("--lat", type=float, default=33.96)  # Taibai Shan, where the emulator's geo fix usually is
p.add_argument("--lon", type=float, default=107.78)
p.add_argument("--steps", type=int, default=60, help="positions to send, ~50 m apart")
p.add_argument("--every", type=float, default=5, help="seconds between positions")
p.add_argument("--stop-sharing-at", type=int, help="step at which to 停止共享")
p.add_argument("--rename-at", type=int, help="step at which to 改昵称 (the team sees it at once, #184)")
p.add_argument("--rename", default="老李", help="the 昵称 for --rename-at")
p.add_argument("--leave", action="store_true", help="退出队伍 at the end")
p.add_argument("--create", action="store_true", help="make the team instead of joining")
a = p.parse_args()

HEAD = {
    "X-Device-Id": a.device_id or str(uuid.uuid4()),
    "X-Client-Version": str(a.client_version),
    "Content-Type": "application/json",
}


def token_exp(token: str) -> int:
    """The JWT exp (Unix seconds); tokens without one are not usable Polaris access tokens."""
    try:
        payload = token.split(".")[1]
        payload += "=" * (-len(payload) % 4)
        exp = json.loads(base64.urlsafe_b64decode(payload)).get("exp")
        if not isinstance(exp, (int, float)) or exp <= 0:
            raise ValueError
        return int(exp)
    except Exception as e:
        raise SystemExit("Polaris 访问令牌格式不对：需要一枚受控测试用户的短期 access token（JWT）") from e


class TokenStore:
    def __init__(self):
        self.token = ""

    def _read(self, prompt: bool) -> str:
        if a.token_file and os.path.isfile(a.token_file):
            with open(a.token_file, encoding="utf-8") as f:
                tok = f.read().strip()
            if tok:
                return tok
        if os.environ.get("POLARIS_ACCESS_TOKEN"):
            return os.environ["POLARIS_ACCESS_TOKEN"].strip()
        if prompt and sys.stdin.isatty():
            return getpass.getpass("受控测试用户的短期 Polaris access token（不回显）: ").strip()
        raise SystemExit(
            "需要受控测试用户的短期 Polaris 访问令牌：设 POLARIS_ACCESS_TOKEN 或 --token-file，"
            "或在终端运行时按提示输入。不要把令牌放进命令行或日志。"
        )

    def get(self) -> str:
        now = time.time()
        if self.token:
            try:
                if token_exp(self.token) > now + 15:
                    return self.token
            except SystemExit:
                self.token = ""
        self.token = self._read(prompt=True)
        exp = token_exp(self.token)
        if exp <= now + 15:
            self.token = self._read(prompt=sys.stdin.isatty())
            exp = token_exp(self.token)
            if exp <= now + 15:
                raise SystemExit("Polaris 访问令牌已失效，请为受控测试用户重新取得一枚短期访问令牌后重试")
        return self.token

    def reacquire(self) -> str:
        self.token = ""
        if a.token_file and os.path.isfile(a.token_file):
            with open(a.token_file, encoding="utf-8") as f:
                tok = f.read().strip()
            if tok and token_exp(tok) > time.time() + 15:
                self.token = tok
                return tok
        if sys.stdin.isatty():
            self.token = self._read(prompt=True)
            if token_exp(self.token) > time.time() + 15:
                return self.token
        raise SystemExit(
            "Polaris 访问令牌已失效或被拒（401）。请为受控测试用户重新取得短期访问令牌"
            "（Polaris access token 约 10 分钟有效），更新 POLARIS_ACCESS_TOKEN / 令牌文件后重试。"
        )


TOKENS = TokenStore()


def call(method, path, body=None, retry_auth=True):
    token = TOKENS.get()
    h = dict(HEAD, Authorization="Bearer " + token)
    req = urllib.request.Request(a.api + "/v1" + path, json.dumps(body).encode() if body is not None else None, h, method=method)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            raw = r.read()
            return json.loads(raw) if raw else None
    except urllib.error.HTTPError as e:
        detail = e.read().decode(errors="replace").replace(token, "<redacted>")
        if e.code == 401 and retry_auth:
            TOKENS.reacquire()
            return call(method, path, body, retry_auth=False)
        if e.code == 426:
            raise SystemExit(
                f"{method} {path}: 426 需要更新客户端版本；请把 --client-version / STARS_CLIENT_VERSION "
                f"设为测试 APK 的 versionCode（当前 {a.client_version}）"
            )
        raise SystemExit(f"{method} {path}: {e.code} {detail}")


# Open or fetch the account bound to the controlled Polaris subject; only POST /v1/me creates it.
call("POST", "/me", {})
call("PUT", "/me/nickname", {"nickname": a.name})
team = call("POST", "/teams", {}) if a.create else call("POST", "/teams/join", {"code": a.code})
tid = team["id"]
print(f"队伍 {tid}，加入码 {team['code']}，{len(team['members'])} 人")
say = lambda text: call("POST", f"/teams/{tid}/messages", {"kind": "text", "text": text})
say("我到了，跟在后面")

bearing = math.radians(40)  # walk north-east, ~50 m a step
for i in range(a.steps):
    if i == a.rename_at:
        call("PUT", "/me/nickname", {"nickname": a.rename})
    if i == a.stop_sharing_at:
        call("PUT", f"/teams/{tid}/sharing", {"sharing": False})
        say("先停一下共享，省电")
        print("停止共享")
    d = i * 50 / 111_000
    lat, lon = a.lat + d * math.cos(bearing), a.lon + d * math.sin(bearing) / math.cos(math.radians(a.lat))
    if a.stop_sharing_at is None or i < a.stop_sharing_at:
        call("POST", f"/teams/{tid}/positions", {"positions": [{"time": int(time.time()), "lat": lat, "lon": lon, "battery": max(5, 80 - i)}]})
    if i == a.steps // 2:
        call("POST", f"/teams/{tid}/messages", {"kind": "location", "lat": lat, "lon": lon})
        say("这里有水源")
    print(f"{i + 1}/{a.steps} {lat:.5f},{lon:.5f}", flush=True)
    time.sleep(a.every)

if a.leave:
    say("我先撤了")
    call("POST", f"/teams/{tid}/leave")
    print("退出队伍")

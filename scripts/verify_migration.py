#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
TGFileBot 密码代际轮换 —— 真实进程 + 真实 HTTP 端到端验证脚本。

它会:
  1. 用当前仓库源码 `go build` 出真实二进制;
  2. 在独立临时目录构造 config.json（本地配置, 不接触 Telegram）;
  3. 调用二进制的 `-rotate-password` 离线维护动作执行**真实的轮换落盘路径**
     （与 Bot `/password` 命令共用 RotatePassword -> refreshConf -> saveConf）;
  4. 以 `-http-only` 模式启动**真实编译出的服务进程**, 通过真实 TCP HTTP
     请求访问 `/authcheck` 与 `/stream` 鉴权入口, 用 Python 独立计算
     v2 HMAC 令牌与旧六位 MD5 hash 作为请求凭据;
  5. 杀掉并重启服务进程（真实进程重启）, 校验宽限剩余时间按 config.json 中
     绝对轮换时间戳继续计算, 不重置/不延长;
  6. 覆盖 A1/A2/A3/A5/A8 的可观察行为。A4/A6/A7 由 rotation_test.go 中
     的 Go 测试（含 -race）覆盖。

用法:
    python scripts/verify_migration.py                # 自动构建并验证
    python scripts/verify_migration.py --binary PATH # 使用已构建的二进制
退出码 0 表示全部检查通过。
"""

import argparse
import datetime as dt
import hashlib
import hmac
import json
import os
import pathlib
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

REPO = pathlib.Path(__file__).resolve().parent.parent
UID = 42

PASS_COUNT = 0
FAIL_COUNT = 0
FAILURES = []


def check(name, cond, detail=""):
    global PASS_COUNT, FAIL_COUNT
    if cond:
        PASS_COUNT += 1
        print(f"  [PASS] {name}")
    else:
        FAIL_COUNT += 1
        FAILURES.append((name, detail))
        print(f"  [FAIL] {name}  {detail}")


def free_port():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def token_v2(uid, password):
    mac = hmac.new(
        password.encode("utf-8"),
        f"tgfilebot:hash:v2:{uid}".encode("utf-8"),
        hashlib.sha256,
    ).digest()[:16]
    return "v2_" + mac.hex()


def token_legacy(uid, password):
    return hashlib.md5(f"{uid}{password}".encode("utf-8")).hexdigest()[:6]


def write_config(path, cfg):
    path.write_text(json.dumps(cfg, ensure_ascii=False, indent=2), encoding="utf-8")


def read_config(path):
    return json.loads(path.read_text(encoding="utf-8"))


def parse_rot_epoch(cfg):
    """把 Go 落盘的 RFC3339 passwordRotatedAt 解析为 epoch 秒。"""
    raw = cfg.get("passwordRotatedAt")
    if not raw:
        return None
    s = raw.replace("Z", "+00:00")
    return dt.datetime.fromisoformat(s).timestamp()


def http_request(port, path, query=None, method="GET", timeout=10):
    url = f"http://127.0.0.1:{port}{path}"
    if query:
        url += "?" + urllib.parse.urlencode(query)
    req = urllib.request.Request(url, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", "replace")
            headers = {k.lower(): v for k, v in resp.headers.items()}
            status = resp.status
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", "replace")
        headers = {k.lower(): v for k, v in e.headers.items()}
        status = e.code
    try:
        body = json.loads(raw) if raw else {}
    except json.JSONDecodeError:
        body = {"raw": raw}
    return status, headers, body


def wait_ready(port, timeout=20.0):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            status, _, _ = http_request(port, "/livez")
            if status == 200:
                return True
            last = f"livez status={status}"
        except Exception as e:  # 进程尚未监听
            last = str(e)
        time.sleep(0.25)
    print(f"  [WARN] 等待 /livez 就绪超时: {last}")
    return False


class ServerProcess:
    def __init__(self, binary, files_dir, log_path):
        self.binary = binary
        self.files_dir = files_dir
        self.log = open(log_path, "wb")
        self.proc = None

    def start(self, port):
        self.proc = subprocess.Popen(
            [str(self.binary), "-files", str(self.files_dir), "-http-only"],
            cwd=str(REPO),
            stdout=self.log,
            stderr=subprocess.STDOUT,
        )
        if not wait_ready(port):
            tail = pathlib.Path(self.log.name).read_text(encoding="utf-8", errors="replace")[-2000:]
            raise RuntimeError(f"http-only 服务未就绪, 日志尾部:\n{tail}")

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=8)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=8)
        if self.log:
            self.log.close()
            self.log = None


def run_rotate(binary, files_dir, new_password, grace):
    cmd = [str(binary), "-files", str(files_dir), "-rotate-password", new_password]
    if grace:
        cmd += ["-grace", grace]
    env = os.environ.copy()
    env.setdefault("GOPROXY", "https://goproxy.cn,direct")
    env.setdefault("GOSUMDB", "off")
    p = subprocess.run(cmd, cwd=str(REPO), capture_output=True, text=True, timeout=60, env=env)
    if p.returncode != 0:
        print("  rotate stdout:", p.stdout)
        print("  rotate stderr:", p.stderr)
        raise RuntimeError(f"-rotate-password 退出码 {p.returncode}")
    return (p.stdout or "") + (p.stderr or "")


def build_binary():
    suffix = ".exe" if sys.platform == "win32" else ""
    work = pathlib.Path(tempfile.mkdtemp(prefix="tgfb-verify-build-"))
    binary = work / f"tgfilebot-verify{suffix}"
    env = os.environ.copy()
    env["GOPROXY"] = "https://goproxy.cn,direct"
    env["GOSUMDB"] = "off"
    print(f"[setup] 构建二进制: {binary}")
    p = subprocess.run(
        ["go", "build", "-o", str(binary), "."],
        cwd=str(REPO), env=env, capture_output=True, text=True, timeout=600,
    )
    if p.returncode != 0:
        print(p.stdout)
        print(p.stderr)
        raise RuntimeError("go build 失败")
    return binary


def expect_auth(port, query, want_status=200, want_generation=None, want_migrated=None,
                want_credential=None, want_legacy=None, want_error_contains=None):
    status, headers, body = http_request(port, "/authcheck", query)
    ok = status == want_status
    detail = f"status={status} body={body}"
    check(f"HTTP {query.get('hash') or query.get('key')} -> {want_status}", ok, detail)
    if want_status == 200:
        if want_generation:
            check(f"  generation={want_generation}", body.get("generation") == want_generation,
                  f"got {body.get('generation')} body={body}")
            check(f"  响应头 X-Auth-Generation={want_generation}",
                  headers.get("x-auth-generation") == want_generation, str(headers))
        if want_migrated is not None:
            check(f"  migrated={want_migrated}", bool(body.get("migrated")) == want_migrated, str(body))
            if want_migrated:
                check("  迁移响应头 X-Auth-Migration 存在",
                      headers.get("x-auth-migration") == "previous-generation-grace", str(headers))
        if want_credential:
            check(f"  credential={want_credential}", body.get("credential") == want_credential, str(body))
        if want_legacy is not None:
            check(f"  legacyHash={want_legacy}", bool(body.get("legacyHash")) == want_legacy, str(body))
    else:
        if want_error_contains:
            err = body.get("error", "")
            check(f"  拒绝原因包含 {want_error_contains!r}", want_error_contains in err, f"error={err}")
    return status, headers, body


def scenario_baseline(binary, work):
    print("\n=== 场景 A: 未轮换时既有行为不变 (A8) ===")
    d = work / "baseline"
    d.mkdir()
    port = free_port()
    cfg = {"userID": UID, "port": port, "password": "base-secret", "disableLegacyHash": False}
    write_config(d / "config.json", cfg)
    log = work / "baseline-server.log"
    srv = ServerProcess(binary, d, log)
    try:
        srv.start(port)
        expect_auth(port, {"key": "base-secret"}, want_generation="current", want_credential="key")
        expect_auth(port, {"hash": token_v2(UID, "base-secret")},
                    want_generation="current", want_credential="v2")
        expect_auth(port, {"hash": token_legacy(UID, "base-secret")},
                    want_generation="current", want_credential="legacy-hash", want_legacy=True)
        expect_auth(port, {"key": "wrong"}, want_status=401, want_error_contains="无效的密码")
        status, headers, body = http_request(port, "/stream",
                                             {"cid": "123", "mid": "456",
                                              "hash": token_v2(UID, "base-secret")})
        # 鉴权通过后因无 Telegram 客户端而 404; 关键是不能是 401
        check("/stream 当代令牌通过鉴权(非401)", status != 401, f"status={status}")
        check("/stream 响应头代际=current", headers.get("x-auth-generation") == "current", str(headers))
    finally:
        srv.stop()


def scenario_grace_restart(binary, work):
    print("\n=== 场景 B: 轮换宽限 + 真实进程重启按绝对时间续算 (A1/A5) ===")
    d = work / "grace"
    d.mkdir()
    port1 = free_port()
    cfg = {"userID": UID, "port": port1, "password": "old-secret",
           "passwordGraceSeconds": 30, "disableLegacyHash": False}
    write_config(d / "config.json", cfg)

    rotate_log = run_rotate(binary, d, "new-secret", "30s")
    print("  rotate:", " ".join(rotate_log.splitlines()[-1:]))
    persisted = read_config(d / "config.json")
    check("轮换落盘: password=new-secret", persisted.get("password") == "new-secret", str(persisted))
    check("轮换落盘: previousPassword=old-secret", persisted.get("previousPassword") == "old-secret", str(persisted))
    check("轮换落盘: passwordGraceDuration=30s(ns)", persisted.get("passwordGraceDuration") == 30_000_000_000,
          str(persisted.get("passwordGraceDuration")))
    rot_epoch = parse_rot_epoch(persisted)
    check("轮换落盘: passwordRotatedAt 可解析", rot_epoch is not None, str(persisted.get("passwordRotatedAt")))

    log1 = work / "grace-server1.log"
    srv1 = ServerProcess(binary, d, log1)
    try:
        srv1.start(port1)
        # 旧代三类凭据
        st, h, body = expect_auth(port1, {"key": "old-secret"},
                                  want_generation="previous", want_migrated=True, want_credential="key")
        rem1 = float(body.get("graceRemainingSeconds", 0))
        expect_auth(port1, {"hash": token_v2(UID, "old-secret")},
                    want_generation="previous", want_migrated=True, want_credential="v2")
        expect_auth(port1, {"hash": token_legacy(UID, "old-secret")},
                    want_generation="previous", want_migrated=True, want_credential="legacy-hash",
                    want_legacy=True)
        # 新代凭据
        expect_auth(port1, {"key": "new-secret"}, want_generation="current", want_credential="key")
        expect_auth(port1, {"hash": token_v2(UID, "new-secret")},
                    want_generation="current", want_credential="v2")
        # 真实 /stream 入口的迁移头
        st, h, _ = http_request(port1, "/stream",
                                {"cid": "123", "mid": "456", "hash": token_v2(UID, "old-secret")})
        check("/stream 旧代 v2 不被 401", st != 401, f"status={st}")
        check("/stream 旧代响应头=previous", h.get("x-auth-generation") == "previous", str(h))
        # 真实 /link 入口走同一鉴权 chokepoint: 鉴权通过后因 link 非 http 而 400,
        # 但迁移响应头必须已写出; 非法令牌在鉴权层即 401。
        st, h, _ = http_request(port1, "/link",
                                {"link": "not-a-telegram-link", "hash": token_v2(UID, "old-secret")})
        check("/link 旧代 v2 通过鉴权(非401, 下游参数400)", st != 401, f"status={st}")
        check("/link 旧代响应头=previous", h.get("x-auth-generation") == "previous", str(h))
        st, _, _ = http_request(port1, "/link",
                                 {"link": "http://t.me/c/123/456", "hash": "v2-bogus-token"})
        check("/link 非法令牌 -> 401", st == 401, f"status={st}")
        # 根状态接口
        st, _, root = http_request(port1, "/")
        rot = root.get("密码轮换", {})
        check("/ 根接口暴露轮换状态", st == 200 and rot.get("previousGraceActive") is True, str(root)[:300])

        # 与绝对时间表核对剩余秒数（容忍请求/调度误差）
        expected_rem = 30 - (time.time() - rot_epoch)
        check("首次观测剩余时间符合绝对时间表", abs(rem1 - expected_rem) < 2.0,
              f"reported={rem1:.2f} expected~{expected_rem:.2f}")
        check("首次观测处于宽限窗口(26~30s)", 26 < rem1 <= 30.5, f"rem1={rem1:.2f}")

        time.sleep(3.0)
        _, _, body_mid = http_request(port1, "/authcheck", {"hash": token_v2(UID, "old-secret")})
        rem_mid = float(body_mid.get("graceRemainingSeconds", 0))
        check("3 秒后剩余时间相应减少", rem_mid < rem1 - 2.0, f"rem1={rem1:.2f} rem_mid={rem_mid:.2f}")
    finally:
        srv1.stop()

    # 真实进程重启: 换端口并重写 config.port（轮换时间戳/宽限原样保留）
    port2 = free_port()
    cfg2 = read_config(d / "config.json")
    cfg2["port"] = port2
    write_config(d / "config.json", cfg2)
    time.sleep(0.5)
    log2 = work / "grace-server2.log"
    srv2 = ServerProcess(binary, d, log2)
    try:
        srv2.start(port2)
        _, _, body_r = expect_auth(port2, {"hash": token_v2(UID, "old-secret")},
                                   want_generation="previous", want_migrated=True, want_credential="v2")
        rem_restart = float(body_r.get("graceRemainingSeconds", 0))
        expected_after_restart = 30 - (time.time() - rot_epoch)
        check("重启后剩余时间按绝对经过时间续算(不重置为30)", rem_restart < 28,
              f"rem_restart={rem_restart:.2f}")
        check("重启后剩余时间与磁盘时间戳一致(±2s)", abs(rem_restart - expected_after_restart) < 2.0,
              f"reported={rem_restart:.2f} expected~{expected_after_restart:.2f}")
        check("重启后剩余时间小于重启前观测(时间未暂停)", rem_restart < rem_mid - 1.0,
              f"rem_mid={rem_mid:.2f} rem_restart={rem_restart:.2f}")
        # 重启后旧六位 hash 仍被接受（开关关闭）
        expect_auth(port2, {"hash": token_legacy(UID, "old-secret")},
                    want_generation="previous", want_credential="legacy-hash", want_legacy=True)
    finally:
        srv2.stop()


def scenario_expiry_after_restart(binary, work):
    print("\n=== 场景 C: 宽限结束后（含重启加载）旧代令牌彻底失效 (A2/A5) ===")
    d = work / "expiry"
    d.mkdir()
    port = free_port()
    cfg = {"userID": UID, "port": port, "password": "old-pw", "disableLegacyHash": False}
    write_config(d / "config.json", cfg)
    run_rotate(binary, d, "new-pw", "2s")
    # 等待宽限真实结束后再启动服务（服务进程本身就是从磁盘加载轮换状态的新进程）
    time.sleep(2.8)
    log = work / "expiry-server.log"
    srv = ServerProcess(binary, d, log)
    try:
        srv.start(port)
        expect_auth(port, {"hash": token_v2(UID, "old-pw")},
                    want_status=401, want_error_contains="宽限")
        expect_auth(port, {"hash": token_legacy(UID, "old-pw")},
                    want_status=401, want_error_contains="宽限")
        expect_auth(port, {"key": "old-pw"}, want_status=401)
        expect_auth(port, {"hash": token_v2(UID, "new-pw")},
                    want_generation="current", want_credential="v2")
        expect_auth(port, {"key": "new-pw"}, want_generation="current", want_credential="key")
        st, h, _ = http_request(port, "/stream",
                                {"cid": "1", "mid": "2", "hash": token_v2(UID, "old-pw")})
        check("/stream 过期旧代令牌 -> 401", st == 401, f"status={st}")
    finally:
        srv.stop()


def scenario_legacy_switch(binary, work):
    print("\n=== 场景 D: disableLegacyHash 开启后六位短 hash 一律拒绝 (A3) ===")
    d = work / "legacy-off"
    d.mkdir()
    port = free_port()
    cfg = {"userID": UID, "port": port, "password": "old-pw", "disableLegacyHash": True}
    write_config(d / "config.json", cfg)
    run_rotate(binary, d, "new-pw", "60s")
    log = work / "legacy-server.log"
    srv = ServerProcess(binary, d, log)
    try:
        srv.start(port)
        expect_auth(port, {"hash": token_legacy(UID, "old-pw")},
                    want_status=401, want_error_contains="禁用")
        expect_auth(port, {"hash": token_legacy(UID, "new-pw")},
                    want_status=401, want_error_contains="禁用")
        # v2 与明文 key 不受开关影响, 旧代在宽限内仍迁移通过
        expect_auth(port, {"hash": token_v2(UID, "old-pw")},
                    want_generation="previous", want_migrated=True, want_credential="v2")
        expect_auth(port, {"key": "old-pw"},
                    want_generation="previous", want_migrated=True, want_credential="key")
        expect_auth(port, {"key": "new-pw"}, want_generation="current", want_credential="key")
    finally:
        srv.stop()


def scenario_explicit_zero(binary, work):
    print("\n=== 场景 E: 显式宽限 0 覆盖配置默认, 旧令牌立即失效 (A2/0语义) ===")
    d = work / "zero-grace"
    d.mkdir()
    port = free_port()
    # 配置里存在 600s 默认宽限, 但 CLI 显式 -grace 0 必须覆盖它
    cfg = {"userID": UID, "port": port, "password": "old-pw",
           "passwordGraceSeconds": 600, "disableLegacyHash": False}
    write_config(d / "config.json", cfg)
    run_rotate(binary, d, "zero-new", "0")
    persisted = read_config(d / "config.json")
    # PasswordGrace 带 omitempty: 0 时该键不会写入, 重载后零值即“立即失效”
    check("显式 0 落盘 passwordGraceDuration=0(或缺省)",
          persisted.get("passwordGraceDuration", 0) == 0,
          str(persisted.get("passwordGraceDuration")))
    log = work / "zero-server.log"
    srv = ServerProcess(binary, d, log)
    try:
        srv.start(port)
        expect_auth(port, {"hash": token_v2(UID, "old-pw")},
                    want_status=401, want_error_contains="宽限")
        expect_auth(port, {"hash": token_legacy(UID, "old-pw")},
                    want_status=401, want_error_contains="宽限")
        expect_auth(port, {"key": "old-pw"}, want_status=401)
        expect_auth(port, {"key": "zero-new"}, want_generation="current", want_credential="key")
        expect_auth(port, {"hash": token_v2(UID, "zero-new")},
                    want_generation="current", want_credential="v2")
    finally:
        srv.stop()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--binary", default="", help="跳过构建, 使用指定二进制")
    ap.add_argument("--keep", action="store_true", help="保留临时工作目录")
    args = ap.parse_args()

    work = pathlib.Path(tempfile.mkdtemp(prefix="tgfb-migration-verify-"))
    print(f"[setup] 临时工作目录: {work}")
    try:
        if args.binary:
            binary = pathlib.Path(args.binary)
            if not binary.exists():
                raise SystemExit(f"指定的二进制不存在: {binary}")
        else:
            binary = build_binary()

        scenario_baseline(binary, work)
        scenario_grace_restart(binary, work)
        scenario_expiry_after_restart(binary, work)
        scenario_legacy_switch(binary, work)
        scenario_explicit_zero(binary, work)
    except Exception as e:
        print(f"\n[ERROR] 验证流程异常: {e}")
        FAILURES.append(("scenario-exception", repr(e)))
    finally:
        if args.keep:
            print(f"[setup] 保留工作目录: {work}")
        else:
            shutil.rmtree(work, ignore_errors=True)

    print("\n" + "=" * 64)
    failed = len(FAILURES)
    print(f"结果: {PASS_COUNT} 项通过, {failed} 项失败")
    if FAILURES:
        print("失败项:")
        for name, detail in FAILURES:
            print(f"  - {name}: {detail}")
        sys.exit(1)
    print("全部端到端检查通过 ✅")
    sys.exit(0)


if __name__ == "__main__":
    main()

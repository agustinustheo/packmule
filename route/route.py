#!/usr/bin/env python3
"""Packmule composite routing action implementation (Python 3 stdlib only).

All configuration is read from environment variables to prevent shell/template
injection. The router token is never printed or echoed in errors or outputs.
"""

from __future__ import annotations

import hashlib
import http.client
import json
import os
import re
import signal
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any

POLICY_PACKMULE_PREFERRED = "packmule-preferred"
POLICY_PACKMULE_ONLY = "packmule-only"
POLICY_BLACKSMITH_ONLY = "blacksmith-only"
VALID_POLICIES = (
    POLICY_PACKMULE_PREFERRED,
    POLICY_PACKMULE_ONLY,
    POLICY_BLACKSMITH_ONLY,
)

REPO_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")
LABEL_RE = re.compile(r"^[A-Za-z0-9_.:-]{1,64}$")
RES_ID_RE = re.compile(r"^res_[0-9a-f]{24}$")
SAFE_KEY_RE = re.compile(r"[^A-Za-z0-9_.:/-]+")


def log(msg: str) -> None:
    sys.stderr.write(f"packmule route: {msg}\n")
    sys.stderr.flush()


def fail(msg: str) -> None:
    log(f"ERROR: {msg}")
    sys.exit(1)


def has_control_chars(s: str) -> bool:
    return any(ord(ch) < 32 or ord(ch) == 127 for ch in s)


def parse_policy() -> str:
    raw = os.environ.get("INPUT_POLICY")
    if raw is None or raw == "":
        return POLICY_PACKMULE_PREFERRED
    policy = raw.strip()
    if policy not in VALID_POLICIES:
        fail(
            f"invalid policy {raw!r}: must be one of "
            + ", ".join(VALID_POLICIES)
        )
    return policy


def encode_fallback(raw: str) -> str:
    s = (raw or "").strip()
    if not s:
        s = "blacksmith-4vcpu-ubuntu-2404"
    if has_control_chars(s):
        fail("fallback_runner must not contain control characters or newlines")
    if s.startswith("[") or s.startswith('"'):
        try:
            parsed = json.loads(s)
        except json.JSONDecodeError as exc:
            fail(f"fallback_runner is not valid JSON: {exc}")
        if isinstance(parsed, str):
            if not parsed.strip() or has_control_chars(parsed):
                fail("fallback_runner JSON string must be non-empty without control characters")
            return json.dumps(parsed, ensure_ascii=True, separators=(",", ":"))
        if isinstance(parsed, list) and parsed and all(
            isinstance(x, str) and x.strip() and not has_control_chars(x)
            for x in parsed
        ):
            return json.dumps(parsed, ensure_ascii=True, separators=(",", ":"))
        fail("fallback_runner JSON must be a non-empty string or array of strings")
    return json.dumps(s, ensure_ascii=True, separators=(",", ":"))


def parse_positive_float(name: str, default: float, max_val: float) -> float:
    raw = (os.environ.get(name) or "").strip()
    if not raw:
        return default
    try:
        v = float(raw)
    except ValueError:
        fail(f"{name} must be a positive number")
    if not (0 < v <= max_val):
        fail(f"{name} must be between 0 and {max_val}")
    return v


def parse_positive_int(name: str, default: int, min_val: int, max_val: int) -> int:
    raw = (os.environ.get(name) or "").strip()
    if not raw:
        return default
    try:
        v = int(raw)
    except ValueError:
        fail(f"{name} must be an integer")
    if not (min_val <= v <= max_val):
        fail(f"{name} must be between {min_val} and {max_val}")
    return v


def parse_labels(raw: str) -> list[str]:
    s = (raw or "").strip()
    if not s:
        s = "self-hosted,packmule"
    if s.startswith("["):
        try:
            parsed = json.loads(s)
        except json.JSONDecodeError as exc:
            fail(f"labels is not valid JSON: {exc}")
        if not isinstance(parsed, list) or not all(isinstance(x, str) for x in parsed):
            fail("labels JSON must be an array of strings")
        items = [x.strip() for x in parsed if x.strip()]
    else:
        items = [x.strip() for x in s.split(",") if x.strip()]
    if not items or len(items) > 50:
        fail("labels must contain between 1 and 50 labels")
    for lbl in items:
        if not LABEL_RE.match(lbl):
            fail(f"invalid label {lbl!r}")
        if lbl.lower().startswith("packmule-res-"):
            fail("labels must not use the reserved packmule-res- prefix")
    return items


def validate_url(raw: str) -> str:
    s = raw.strip().rstrip("/")
    if not s or has_control_chars(s) or any(ch.isspace() for ch in s):
        raise ValueError("coordinator_url must be a valid http:// or https:// URL")
    u = urllib.parse.urlparse(s)
    if u.scheme not in ("http", "https") or not u.netloc or u.username or u.password or u.query or u.fragment:
        raise ValueError("coordinator_url must be an http:// or https:// URL with a host and no credentials/query")
    return s


def validate_token(raw: str) -> str:
    tok = raw.strip()
    if not tok or has_control_chars(tok):
        raise ValueError("coordinator_token is empty or contains invalid characters")
    return tok


def parse_repo() -> str:
    repo = (os.environ.get("INPUT_REPO") or os.environ.get("GITHUB_REPOSITORY") or "").strip()
    if not REPO_RE.match(repo):
        fail("repo (or GITHUB_REPOSITORY) must be owner/name")
    return repo


def build_idempotency_key(repo: str, attempt: int = 0) -> str:
    run_id = (os.environ.get("GITHUB_RUN_ID") or "0").strip()
    run_attempt = (os.environ.get("GITHUB_RUN_ATTEMPT") or "1").strip()
    job_raw = (os.environ.get("INPUT_JOB_KEY") or os.environ.get("GITHUB_JOB") or "job").strip()

    safe_run = SAFE_KEY_RE.sub("-", run_id).strip("-") or "0"
    safe_att = SAFE_KEY_RE.sub("-", run_attempt).strip("-") or "1"
    safe_job = SAFE_KEY_RE.sub("-", job_raw).strip("-") or "job"
    if safe_job != job_raw:
        digest = hashlib.sha256(job_raw.encode("utf-8")).hexdigest()[:12]
        safe_job = f"{safe_job[:32]}-{digest}"

    suffix = f":r{attempt}" if attempt > 0 else ""
    key = f"{repo}:{safe_run}:{safe_att}:{safe_job}{suffix}"
    if len(key) > 128:
        digest = hashlib.sha256(key.encode("utf-8")).hexdigest()[:16]
        key = f"{key[:111]}-{digest}"
    return key


def write_outputs(runner_json: str, target: str, policy: str, reservation_id: str, reason: str) -> None:
    # Verify runner_json is valid single-line JSON before emitting.
    json.loads(runner_json)
    run_attempt = (os.environ.get("GITHUB_RUN_ATTEMPT") or "1").strip() or "1"
    outputs = {
        "runner": runner_json,
        "target": target,
        "policy": policy,
        "reservation_id": reservation_id,
        "reason": reason,
        "run_attempt": run_attempt,
    }
    for k, v in outputs.items():
        if "\n" in v or "\r" in v:
            fail(f"refusing to write multiline value for output {k}")

    out_path = os.environ.get("GITHUB_OUTPUT")
    if out_path:
        with open(out_path, "a", encoding="utf-8") as fh:
            for k, v in outputs.items():
                fh.write(f"{k}={v}\n")
    else:
        for k, v in outputs.items():
            sys.stdout.write(f"{k}={v}\n")
        sys.stdout.flush()


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


HTTP = urllib.request.build_opener(NoRedirect())


def http_json(
    method: str,
    url: str,
    token: str,
    timeout: float,
    payload: dict[str, Any] | None = None,
) -> tuple[int, dict[str, Any] | None, str]:
    """Perform an authenticated HTTP JSON call.

    Returns (status_code, parsed_json_or_none, transport_error_string).
    status_code == 0 indicates a transport/timeout/unreachable failure.
    Never includes token in returned error strings.
    """
    data = None
    headers = {
        "Authorization": f"Bearer {token}",
        "Accept": "application/json",
        "User-Agent": "packmule-route-action",
    }
    if payload is not None:
        data = json.dumps(payload, separators=(",", ":")).encode("utf-8")
        headers["Content-Type"] = "application/json"

    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with HTTP.open(req, timeout=timeout) as resp:
            raw = resp.read(1 << 20)
            body = json.loads(raw.decode("utf-8")) if raw else {}
            if not isinstance(body, dict):
                return resp.status, None, "invalid JSON response"
            return resp.status, body, ""
    except urllib.error.HTTPError as exc:
        body = None
        try:
            raw = exc.read(1 << 20)
            if raw:
                parsed = json.loads(raw.decode("utf-8"))
                if isinstance(parsed, dict):
                    body = parsed
        except Exception:
            body = None
        return exc.code, body, ""
    except (urllib.error.URLError, OSError, http.client.HTTPException, ValueError) as exc:
        return 0, None, type(exc).__name__



def cancel_best_effort(base_url: str, token: str, res_id: str, http_timeout: float) -> None:
    if not RES_ID_RE.match(res_id):
        return
    http_json(
        "POST",
        f"{base_url}/v1/reservations/{res_id}/cancel",
        token,
        min(http_timeout, 5.0),
        payload=None,
    )


def extract_ready_runner_json(res: dict[str, Any]) -> str:
    unique_label = res.get("label")
    runner_labels = res.get("runner_labels")
    if not isinstance(unique_label, str) or not unique_label.startswith("packmule-res-"):
        raise ValueError("reservation missing valid unique label")
    if (
        not isinstance(runner_labels, list)
        or not runner_labels
        or not all(isinstance(x, str) and LABEL_RE.match(x) for x in runner_labels)
    ):
        raise ValueError("reservation missing valid runner_labels")
    if runner_labels != [unique_label]:
        raise ValueError("reservation runner_labels does not include unique reservation label")
    return json.dumps(runner_labels, ensure_ascii=True, separators=(",", ":"))


def poll_until_ready(
    base_url: str,
    token: str,
    res: dict[str, Any],
    deadline: float,
    poll_interval: float,
    http_timeout: float,
    local_only: bool,
) -> tuple[str, dict[str, Any] | None]:
    """Poll reservation until ready, terminal, unreachable, or deadline.

    Returns (outcome, reservation_dict) where outcome is one of:
    'ready', 'failed', 'expired', 'cancelled', 'running', 'completed',
    'timeout', 'unreachable', 'invalid'.
    """
    res_id = str(res.get("id") or "")
    if not RES_ID_RE.match(res_id):
        return "invalid", None

    consecutive_errors = 0
    while True:
        state = str(res.get("state") or "")
        if state == "ready":
            return "ready", res
        if state in ("failed", "expired", "cancelled", "running", "completed"):
            return state, res
        if state not in ("pending", "provisioning"):
            return "invalid", res

        remaining = deadline - time.monotonic()
        if remaining <= 0:
            cancel_best_effort(base_url, token, res_id, http_timeout)
            return "timeout", res

        # Leave time for a final status request even with a long poll interval.
        final_poll = remaining <= poll_interval
        time.sleep(max(0, remaining - min(0.1, remaining / 4)) if final_poll else poll_interval)
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            cancel_best_effort(base_url, token, res_id, http_timeout)
            return "timeout", res

        req_timeout = min(http_timeout, remaining)
        code, body, err = http_json(
            "GET",
            f"{base_url}/v1/reservations/{res_id}",
            token,
            req_timeout,
        )
        if code == 200 and body is not None and body.get("id") == res_id:
            if final_poll and body.get("state") in ("pending", "provisioning"):
                time.sleep(max(0, deadline - time.monotonic()))
            consecutive_errors = 0
            res = body
            continue
        if code in (401, 403):
            return "auth_error", res
        if code == 404:
            return "failed", res
        consecutive_errors += 1
        log(f"poll error for {res_id} (status={code}, err={err or 'http_error'})")
        if not local_only and consecutive_errors >= 3:
            cancel_best_effort(base_url, token, res_id, http_timeout)
            return "unreachable", res


def main() -> None:
    policy = parse_policy()
    local_only = policy == POLICY_PACKMULE_ONLY
    fallback = "" if local_only else encode_fallback(os.getenv("INPUT_FALLBACK_RUNNER", ""))

    def overflow(reason: str) -> None:
        if local_only:
            fail(f"packmule-only routing failed: {reason}")
        if reason in ("auth_error", "forbidden", "invalid_config", "unconfigured", "invalid_response"):
            print(f"::warning::Packmule routing unavailable ({reason}), using fallback runner")
        log(f"selecting fallback runner ({reason})")
        write_outputs(fallback, "fallback", policy, "", reason)

    if policy == POLICY_BLACKSMITH_ONLY:
        return overflow(policy)

    url = os.getenv("INPUT_COORDINATOR_URL", "")
    token = os.getenv("INPUT_COORDINATOR_TOKEN", "")
    if not url or not token:
        return overflow("unconfigured")
    try:
        url = validate_url(url)
        token = validate_token(token)
    except ValueError:
        return overflow("invalid_config")

    repo = parse_repo()
    timeout = parse_positive_float("INPUT_PROVISION_TIMEOUT_SECONDS", 90, 3600)
    interval = parse_positive_float("INPUT_POLL_INTERVAL_SECONDS", 2, 60)
    http_timeout = parse_positive_float("INPUT_HTTP_TIMEOUT_SECONDS", 5, 60)
    warm_only = os.getenv("INPUT_WARM_ONLY", "false").strip().lower() or "false"
    if warm_only not in ("true", "false"):
        fail("warm_only must be true or false")
    request = {
        "warm_only": warm_only == "true",
        "repo": repo,
        "labels": parse_labels(os.getenv("INPUT_LABELS", "")),
        "ttl_seconds": parse_positive_int("INPUT_RESERVATION_TTL_SECONDS", 300, 10, 3600),
    }

    # Retry uncertain requests with the same key. Only a confirmed terminal
    # reservation permits creating another one for the same job.
    def cancel_by_key() -> None:
        http_json("POST", url + "/v1/reservations/cancel-by-key", token,
                  min(http_timeout, 0.5), {"idempotency_key": request["idempotency_key"]})

    deadline = time.monotonic() + timeout
    attempt = 0
    code = 0
    while (remaining := deadline - time.monotonic()) > 0:
        request["idempotency_key"] = build_idempotency_key(repo, attempt)
        try:
            code, body, error = http_json("POST", url + "/v1/reservations", token,
                                          min(http_timeout, remaining), request)
        except KeyboardInterrupt:
            cancel_by_key()
            raise SystemExit(130) from None
        if code in (200, 201) and body:
            try:
                reason, result = poll_until_ready(url, token, body, deadline, interval, http_timeout, local_only)
            except KeyboardInterrupt:
                cancel_best_effort(url, token, str(body.get("id", "")), http_timeout)
                raise SystemExit(130) from None
            if reason == "auth_error":
                return overflow(reason)
            if reason == "ready" and result:
                try:
                    runner = extract_ready_runner_json(result)
                except ValueError:
                    cancel_best_effort(url, token, result["id"], http_timeout)
                    return overflow("invalid_response")
                return write_outputs(runner, "packmule", policy, result["id"], "")
            if reason in ("running", "completed"):
                fail("reservation already consumed")
            if reason in ("failed", "expired", "cancelled"):
                attempt += 1
        elif code == 0 or code >= 500:
            if error == "TimeoutError" and not local_only:
                cancel_by_key()
            reason = "unreachable"
        elif code == 409 and body and body.get("status") == "full":
            reason = "full"
        elif code == 409:
            fail("conflicting reservation key")
        else:
            return overflow({401: "auth_error", 403: "forbidden"}.get(code, "error"))

        if not local_only:
            return overflow(reason)
        time.sleep(min(interval, max(0, deadline - time.monotonic())))
    if local_only:
        if "idempotency_key" in request and code == 0:
            cancel_by_key()
        fail(f"packmule-only timed out after {timeout:g}s")
    overflow("timeout")


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()

"""Compare a baseline gateway and candidate on the same isolated SQLite fixture."""
import argparse
import contextlib
import hashlib
import http.client
import itertools
import json
import math
import os
from pathlib import Path
import secrets
import signal
import socket
import sqlite3
import subprocess
import tempfile
import time
import urllib.parse

ROOT = Path(__file__).resolve().parents[2]
WORK = ROOT / ".tmp/stats-bench"
DB = WORK / "synthetic.db"
TS_FILE = WORK / "synthetic.end"
COUNT = 1_383_922


@contextlib.contextmanager
def gateway(binary, scratch, stats):
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
    env = dict(PATH="/bin:/usr/bin", HOST="127.0.0.1", PORT=str(port),
               SQLITE_PATH=str(DB), SESSION_SECRET=secrets.token_hex(32),
               TMPDIR=scratch, HOME=scratch, TZ="Asia/Shanghai", UPDATE_TASK="false",
               GOMAXPROCS="2", ERROR_LOG_ENABLED="true", GIN_MODE="release",
               STATS_ROLLUP_ENABLED=str(stats).lower(), STATS_ROLLUP_WORKER="false",
               SEARCH_RATE_LIMIT="1000", GLOBAL_API_RATE_LIMIT="2000")
    with open(WORK / f"{binary}.log", "wb") as log:
        p = subprocess.Popen([str(WORK / binary), "--log-dir", ""], cwd=scratch, env=env,
                             stdin=subprocess.DEVNULL, stdout=log, stderr=log)
        try:
            deadline = time.monotonic() + 60
            while p.poll() is None and time.monotonic() < deadline:
                conn = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
                try:
                    conn.request("GET", "/api/status")
                    r = conn.getresponse()
                    if r.status == 200 and json.loads(r.read())["success"]:
                        break
                except OSError:
                    time.sleep(.1)
                finally:
                    conn.close()
            else:
                raise RuntimeError("isolated gateway startup failed")
            # main installs SIGTERM after a 100 ms startup delay.
            time.sleep(.25)
            yield port
            print("gateway", "peak_KiB",
                  Path(f"/proc/{p.pid}/status").read_text().split("VmHWM:")[1].split()[0])
        finally:
            if p.poll() is None:
                p.send_signal(signal.SIGTERM)
                try:
                    p.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait()
            assert p.returncode == 0, p.returncode


def connect():
    return sqlite3.connect(DB.as_uri() + "?mode=rw", uri=True, timeout=5)


def seed(scratch):
    if DB.exists() or TS_FILE.exists():
        raise RuntimeError("seed requires a new empty workspace")
    with gateway("before", scratch, False):
        pass
    ts = int(time.time()) - 10
    with contextlib.closing(connect()) as db, db:
        db.execute("pragma journal_mode=WAL")
        db.execute("pragma cache_size=-65536")
        for owner in (101, 102):
            db.execute('INSERT INTO users(id,username,role,status,"group",quota,aff_code,auth_version,setting,password) '
                       'VALUES (?,?,?,1,?,500000,?,1,?,?)',
                       (owner, f"fixture{owner}", 10 if owner == 101 else 1, "default", f"fixture{owner}", "{}", "!"))
        for cid in range(1, 6):
            db.execute('INSERT INTO channels(id,name,type,status,"key",base_url) VALUES (?,?,1,2,?,?)',
                       (cid, f"channel{cid}", "unused", "http://127.0.0.1:1"))
        for tid in range(1, 18):
            db.execute('INSERT INTO tokens(id,user_id,"key",name,status,remain_quota,used_quota,expired_time,created_time,"group") '
                       'VALUES (?,?,?,?,1,10000,0,-1,?,?)', (tid, 101 if tid < 17 else 102,
                       secrets.token_hex(24), f"token{tid}", ts - 90 * 86400, "default"))
        # Production also has an old index named idx_created_at_id in this order.
        db.execute("DROP INDEX idx_created_at_id")
        db.execute("CREATE INDEX idx_created_at_id ON logs(id,created_at)")
        db.commit()
        payload = json.dumps({"cache_tokens": 15, "cache_write_tokens": 5,
                              "frt": 123, "admin_info": {"padding": "x" * 560}})
        # Bursts of four entries share a second. Half the traffic belongs to token 1.
        # 32 token/model/channel combinations + another account + refunds and errors.
        for offset in range(0, COUNT, 50000):
            db.execute("""
                WITH RECURSIVE seq(n) AS (
                    SELECT ? UNION ALL SELECT n+1 FROM seq WHERE n+1 < ?
                ), traffic AS (
                    SELECT n,CASE WHEN n%173=0 THEN 17
                        WHEN n%64<32 OR n>=?-500 THEN 1 ELSE 2+(n%64-32)%15 END tid,
                        CASE WHEN n%149=0 THEN 6 WHEN n%113=0 THEN 5 ELSE 2 END kind
                    FROM seq
                ), route AS (
                    SELECT n,tid,kind,tid*2+n/64%2 AS slot FROM traffic
                )
                INSERT INTO logs(user_id,created_at,type,username,token_id,token_name,model_name,
                    quota,prompt_tokens,completion_tokens,use_time,channel_id,"group",is_stream,
                    request_id,other,content,ip,upstream_request_id)
                SELECT 101+(tid=17),?-((?-1-n)/4)*16-1,kind,'fixture'||(101+(tid=17)),tid,'token'||tid,
                    'model-'||(slot%6),100+n%997,500+n%100,100+n%50,1+n%12,slot%5+1,'default',slot%2,
                    printf('request-%030d',n),
                    CASE WHEN kind=5 THEN '{"status_code":503,"error_type":"overloaded"}' ELSE ? END,'','',''
                FROM route""", (offset, min(offset + 50000, COUNT), COUNT, ts, COUNT, payload))
            db.commit()
            if offset % 250000 == 0:
                print("seeded", min(offset + 50000, COUNT), flush=True)
        print("log schema", db.execute("select count(*) from sqlite_master where tbl_name='logs' and type='index'").fetchone())
        print("rows", db.execute("select type,count(1) from logs group by type").fetchall())
        print("fixture", ts, "sqlite", sqlite3.sqlite_version, "size", DB.stat().st_size)
    TS_FILE.write_text(str(ts))


def add_unrelated_history():
    # Exercise unbounded legacy counts without extending the consumption
    # history. Use only the closed benchmark database, after write tests.
    ts = int(TS_FILE.read_text()) - 367 * 86400
    assert DB.is_file() and not DB.is_symlink()
    with contextlib.closing(connect()) as db, db:
        assert db.execute("SELECT max(id) FROM logs").fetchone()[0] == COUNT
        assert db.execute("SELECT username FROM users WHERE id=102").fetchone() == ("fixture102",)
        assert db.execute("SELECT min(created_at) FROM logs").fetchone()[0] > ts
        db.execute("""
            INSERT INTO logs(user_id,created_at,type,username,token_id,token_name,quota,request_id)
            VALUES(102,?,3,'fixture102',17,'token17',334455,'other-account-administration')
        """, (ts,))
        assert db.execute("SELECT id,type,user_id FROM logs ORDER BY created_at LIMIT 1").fetchone() == (
            COUNT + 1, 3, 102)
    print("added one unrelated historical management record", ts)


def verify_rollup():
    end = int(TS_FILE.read_text()) // 3600 * 3600
    with contextlib.closing(connect()) as db:
        hours, rows = db.execute("""
            SELECT count(1),sum(source_count) FROM stats_bucket_states WHERE epoch<>'' AND bucket_start<?
        """, (end,)).fetchone()
        if any(c[1] == "projected_rows" for c in db.execute("PRAGMA table_info(stats_bucket_states)")):
            verified = db.execute("""
                SELECT COUNT(*) FROM stats_bucket_states s
                WHERE s.epoch<>'' AND s.bucket_start<?
                  AND s.projected_rows=(SELECT COUNT(*) FROM stats_usage_hours h WHERE h.bucket_start=s.bucket_start)
            """, (end,)).fetchone()[0]
            assert verified == hours
            print("projection row counts matched", verified, "published hours")
        tail = db.execute("SELECT count(1) FROM logs WHERE created_at>=? AND type IN (2,5,6)", (end,)).fetchone()[0]
        assert rows + tail == COUNT
        # Every nonempty hour and fixture dimension, including refunds and failed attempts.
        expected = db.execute("""
            SELECT created_at/3600*3600,user_id,token_id,channel_id,model_name,is_stream,type,
                   sum(quota),count(1),sum(prompt_tokens),sum(completion_tokens),
                   min(created_at),max(created_at),min(id),max(id)
            FROM logs WHERE created_at<? AND type IN (2,5,6)
            GROUP BY 1,2,3,4,5,6,7 ORDER BY 1,2,3,4,5,6,7
        """, (end,))
        actual = db.execute("""
            SELECT bucket_start,user_id,token_id,channel_id,model_name,is_stream,event_type,
                   quota_sum,event_count,prompt_tokens_sum,completion_tokens_sum,
                   first_at,last_at,first_log_id,last_log_id
            FROM stats_usage_hours WHERE bucket_start<? ORDER BY 1,2,3,4,5,6,7
        """, (end,))
        groups = 0
        for raw, fact in itertools.zip_longest(expected, actual):
            assert raw == fact, (raw, fact)
            groups += 1
        print("all hourly facts match", hours, "hours", rows, "rows", groups, "groups", tail, "tail")


def references(ts):
    sh_day = (ts + 28800) // 86400 * 86400 - 28800
    start = sh_day - 29 * 86400
    seven = sh_day - 6 * 86400
    with contextlib.closing(connect()) as db:
        daily = db.execute("""
            SELECT date(created_at+28800,'unixepoch'),sum(quota),count(1)
            FROM logs WHERE type=2 AND user_id=101 AND token_id=1 AND created_at>=? AND created_at<?
            GROUP BY 1 ORDER BY 1""", (start, ts)).fetchall()
        summary = db.execute("""
            SELECT (created_at+28800)/86400*86400-28800,model_name,sum(quota),count(1)
            FROM logs WHERE type=2 AND user_id=101 AND created_at>=? AND created_at<?
            GROUP BY 1,2 ORDER BY 1,2""", (start, ts)).fetchall()
        flows = [db.execute("""
            SELECT token_id,sum(quota),count(1),max(token_name)
            FROM logs WHERE type=2 AND user_id=101 AND created_at>=? AND created_at<?
            GROUP BY token_id ORDER BY token_id""", (s, ts)).fetchall() for s in (start, seven)]
        cost = db.execute("""
            SELECT (created_at+28800)/86400*86400-28800,channel_id,model_name,sum(quota),count(1),
                   sum(prompt_tokens),sum(completion_tokens)
            FROM logs WHERE type=2 AND created_at>=? AND created_at<?
            GROUP BY 1,2,3 ORDER BY 1,2,3""", (start, ts)).fetchall()
        last = db.execute("""
            SELECT id,created_at,token_id,model_name,quota,request_id FROM logs NOT INDEXED
            WHERE type=2 AND user_id=101 AND created_at<? ORDER BY id DESC LIMIT 100""", (ts,)).fetchall()
        total = db.execute("SELECT count(1) FROM logs WHERE type=2 AND user_id=101 AND created_at<?", (ts,)).fetchone()[0]
        history = db.execute("""
            SELECT id,created_at,token_name,model_name,quota,prompt_tokens,completion_tokens,request_id
            FROM logs WHERE type=2 AND user_id=101 AND token_id=1 AND created_at<?
            ORDER BY created_at DESC,id DESC LIMIT 40""", (ts,)).fetchall()
        history_total = db.execute("""
            SELECT count(1) FROM logs WHERE type=2 AND user_id=101 AND token_id=1 AND created_at<?
            """, (ts,)).fetchone()[0]
        print("oldest log", db.execute(
            "SELECT user_id,type,created_at FROM logs ORDER BY created_at LIMIT 1").fetchone())
    print("baseline", "end", ts, "start", start, "seven_start", seven, "owner_records", total,
          "owner_30d", sum(r[3] for r in summary), "hot_30d", sum(r[2] for r in daily),
          "all_30d", sum(r[4] for r in cost), "hot_history", history_total, flush=True)

    def check(name, data):
        if name == "log":
            assert data["total"] == total
            assert [(v["created_at"], v["token_id"], v["model_name"], v["quota"], v["request_id"])
                    for v in data["items"]] == [r[1:] for r in last]
            assert [v["id"] for v in data["items"]] == list(range(1, 101))
        elif name == "daily":
            assert [(v["date"], int(v["quota"]), int(v["requests"])) for v in data["days"]] == daily
            assert int(data["total_quota"]) == sum(r[1] for r in daily)
        elif name == "log_stat":
            assert data["quota"] == sum(r[2] for r in summary)
        elif name in ("history", "history_next"):
            page = 1 if name == "history" else 2
            assert data["page"] == page and data["page_size"] == 20
            assert data["user_id"] == 101 and data["token_id"] == 1
            assert int(data["total"]) == history_total and data["snapshot"]
            assert [(int(v["id"]), v["created_at"], v["token_name"], v["model_name"], int(v["quota"]),
                     int(v["prompt_tokens"]), int(v["completion_tokens"]), v["request_id"])
                    for v in data["items"]] == history[(page-1)*20:page*20]
        elif name == "summary":
            assert not any(data["sources"].values())
            assert [(v["created_at"], v["model_name"], int(v["quota"]), int(v["requests"]))
                    for v in data["trend"]] == summary
            for field, want in zip(("flow", "seven_day_flow"), flows):
                assert [(v["token_id"], int(v["quota"]), int(v["requests"]), v["token_name"])
                        for v in data[field]] == want
            assert [(int(v["id"]), v["created_at"], v["token_id"], v["model_name"], int(v["quota"]), v["request_id"])
                    for v in data["recent"]] == last[:10]
        elif name == "cost":
            assert data["scope"] == "all" and len(data["channels"]) == 5
            assert [(v["created_at"], v["channel_id"], v["model_name"], int(v["quota"]), int(v["requests"]),
                     int(v["prompt_tokens"]), int(v["completion_tokens"])) for v in data["items"]] == cost

    bucket = dict(start_timestamp=start, end_timestamp=ts, bucket_seconds=86400)
    return {
        "log": (f"/api/log/self?type=2&p=1&page_size=100&end_timestamp={ts-1}", None),
        "daily": ("/api/token/1/usage/daily?days=30", None),
        "summary": ("/api/token/usage-summary", dict(**bucket, seven_day_start=seven)),
        "cost": ("/api/token/cost-breakdown", bucket),
        "log_stat": (f"/api/log/self/stat?start_timestamp={start}&end_timestamp={ts-1}", None),
        "history": ("/api/token/1/usage/history?page=1&page_size=20", None),
        "history_next": ("/api/token/1/usage/history?page=2&page_size=20", None),
    }, check


def stats_references(ts):
    start = (ts + 28800) // 86400 * 86400 - 28800 - 29 * 86400
    start60 = start - 30 * 86400
    common = dict(scope="self", range={"start": start, "end": ts})
    query = dict(**common, queries=[
        dict(id="top", dataset="consumption", group_by=["token_id"],
             metrics=["quota", "consumption_count", "prompt_tokens", "completion_tokens",
                      "cache_read_tokens", "cache_write_tokens", "active_token_count"],
             order_by=[dict(field="quota", direction="desc")], limit=10, include_total=True),
        dict(id="refund", dataset="refund", metrics=["refund_count", "refund_quota"]),
        dict(id="errors", dataset="errors", group_by=["status_code", "error_type"], metrics=["error_count"])
    ])
    activity = dict(**common, entity="token", mode="recent_distinct", limit=10, include_last_event=True)
    events = dict(**common, dataset="errors", filters={"models": ["model-1"]}, page_size=100)
    owner = dict(**common, queries=[
        dict(id="daily", dataset="consumption", granularity="day", group_by=["model"],
             metrics=["quota", "consumption_count", "active_token_count"], limit=500),
        dict(id="flow", dataset="consumption", group_by=["token_id"],
             metrics=["quota", "consumption_count"], include_total=True, limit=100),
    ])
    site = dict(scope="all", range=dict(start=start60, end=ts), queries=[
        dict(id="site", dataset="consumption", group_by=["model", "channel_id"],
             metrics=["quota", "consumption_count", "active_user_count", "active_token_count"],
             include_total=True, limit=100)
    ])
    with contextlib.closing(connect()) as db:
        # Raw log IDs are monotonic with time in this fixture, including same-second bursts.
        flow = db.execute("""
            SELECT token_id,sum(quota),count(1),sum(prompt_tokens),sum(completion_tokens),
                   min(created_at),max(created_at),max(id)
            FROM logs WHERE user_id=101 AND type=2 AND created_at>=? AND created_at<?
            GROUP BY token_id ORDER BY 2 DESC,1""", (start, ts)).fetchall()
        recent = sorted(flow, key=lambda r: (r[6], r[7]), reverse=True)[:10]
        refunds = db.execute("""
            SELECT count(1),sum(quota) FROM logs WHERE user_id=101 AND type=6 AND created_at>=?
            AND created_at<?""", (start, ts)).fetchone()
        errors = db.execute("""
            SELECT created_at,request_id,token_id,model_name FROM logs WHERE user_id=101 AND type=5
            AND created_at>=? AND created_at<? ORDER BY created_at DESC,id DESC""", (start, ts)).fetchall()
        by_model = [r for r in errors if r[3] == "model-1"]
        days = db.execute("""
            SELECT (created_at+28800)/86400*86400-28800,model_name,sum(quota),count(1),count(distinct token_id)
            FROM logs WHERE user_id=101 AND type=2 AND created_at>=? AND created_at<?
            GROUP BY 1,2 ORDER BY 1,2""", (start, ts)).fetchall()
        site_rows = db.execute("""
            SELECT model_name,channel_id,sum(quota),count(1),count(distinct user_id),count(distinct token_id)
            FROM logs WHERE type=2 AND created_at>=? AND created_at<?
            GROUP BY 1,2 ORDER BY 1,2""", (start60, ts)).fetchall()
    print("raw references", len(flow), "tokens", len(errors), "errors",
          len(by_model), "model-1 errors", sum(r[3] == "model-1" for r in errors[:100]), "in last 100")
    assert len(by_model) > 200

    def coverage(result, since=start):
        value = result["coverage"]
        assert value["status"] == "complete" and value["basis"] == "persisted_logs"
        assert value["requested_start"] == since and value["covered_through"] == ts
        assert value["requested_end"] == ts and not value["missing_ranges"]

    def check(name, data):
        if name == "query":
            results = data["results"]
            for key in ("top", "refund", "errors"):
                coverage(results[key])
            top = results["top"]
            assert [(int(v["token_id"]), int(v["quota"]), int(v["consumption_count"]),
                     int(v["prompt_tokens"]), int(v["completion_tokens"])) for v in top["rows"]] == [
                r[:5] for r in flow[:10]]
            assert top["page"]["has_more"]
            total = top["total"]
            assert int(total["active_token_count"]) == len(flow)
            for i, metric in enumerate(("quota", "consumption_count", "prompt_tokens", "completion_tokens"), 1):
                assert int(total[metric]) == sum(r[i] for r in flow)
            for v in [total, *top["rows"]]:
                assert int(v["cache_read_tokens"]) == 15 * int(v["consumption_count"])
                assert int(v["cache_write_tokens"]) == 5 * int(v["consumption_count"])
            assert [(int(v["refund_count"]), int(v["refund_quota"]))
                    for v in results["refund"]["rows"]] == [refunds]
            assert [(v["status_code"], v["error_type"], int(v["error_count"]))
                    for v in results["errors"]["rows"]] == [(503, "overloaded", len(errors))]
        elif name == "activity":
            coverage(data)
            assert [(v["token_id"], v["first_consumed_at"], v["last_consumed_at"],
                     v["last_event"]["request_id"]) for v in data["items"]] == [
                (r[0], r[5], r[6], f"request-{r[7]-1:030d}") for r in recent]
        elif name == "owner30":
            results = data["results"]
            for key in ("daily", "flow"):
                coverage(results[key])
                assert not results[key]["page"]["has_more"]
            assert sorted((v["bucket_start"], v["model"], int(v["quota"]), int(v["consumption_count"]),
                           int(v["active_token_count"])) for v in results["daily"]["rows"]) == days
            assert sorted((v["token_id"], int(v["quota"]), int(v["consumption_count"]))
                          for v in results["flow"]["rows"]) == sorted(r[:3] for r in flow)
            assert int(results["flow"]["total"]["quota"]) == sum(r[1] for r in flow)
        elif name == "site60":
            result = data["results"]["site"]
            coverage(result, start60)
            assert not result["page"]["has_more"]
            assert sorted((v["model"], v["channel_id"], int(v["quota"]), int(v["consumption_count"]),
                           int(v["active_user_count"]), int(v["active_token_count"]))
                          for v in result["rows"]) == site_rows
            assert int(result["total"]["quota"]) == sum(r[2] for r in site_rows)
            assert int(result["total"]["active_user_count"]) == 2
            assert int(result["total"]["active_token_count"]) == 17
        elif name in ("events", "events_next"):
            coverage(data)
            offset = 0 if name == "events" else 100
            assert [(v["created_at"], v["request_id"], v["token_id"], v["model"])
                    for v in data["items"]] == by_model[offset:offset+100]
            assert all(v["status_code"] == 503 and "other" not in v for v in data["items"])
            assert data["page"]["has_more"] and "total" not in data["page"]
    return {
        "query": ("/api/stats/v1/query", query),
        "activity": ("/api/stats/v1/activity", activity),
        "events": ("/api/stats/v1/events", events),
        "events_next": ("/api/stats/v1/events", events.copy()),
        "owner30": ("/api/stats/v1/query", owner),
        "site60": ("/api/stats/v1/query", site),
    }, check


def compare(args, scratch):
    ts = int(TS_FILE.read_text())
    assert (ts+28800)//86400 == (time.time()+28800)//86400, "reseed for a new Shanghai day"
    cases, check = stats_references(ts) if args.v1 else references(ts)
    pat = "nap_" + secrets.token_urlsafe(32)
    grants = ["usage:read", "token_usage:read", "channel:read", "log:read", "api_key:read"]
    with contextlib.closing(connect()) as db, db:
        db.execute("INSERT INTO user_access_tokens (user_id,name,token_hash,token_hint,scopes,expires_at,created_at) "
                   "VALUES (101,?,?,?,?,?,?)", ("bench-"+secrets.token_hex(6), hashlib.sha256(pat.encode()).hexdigest(),
                   pat[-4:], json.dumps(grants), int(time.time())+1800, int(time.time())))
    with gateway(args.mode, scratch, args.mode == "after") as port:
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=90)
        headers = {"Authorization": "Bearer " + pat, "New-Api-User": "101", "Content-Type": "application/json"}
        results = {name: [] for name in cases}
        for i in range(args.rounds + 1):
            snapshot = None
            for name, (path, payload) in cases.items():
                if name == "history_next":
                    assert snapshot
                    path += "&snapshot=" + urllib.parse.quote(snapshot, safe="")
                started = time.perf_counter()
                conn.request("POST" if payload else "GET", path, json.dumps(payload) if payload else None, headers)
                resp = conn.getresponse()
                raw = resp.read()
                duration = round((time.perf_counter()-started)*1000, 2)
                print(i, name, resp.status, duration, "ms", len(raw), "bytes", flush=True)
                assert resp.status == 200, (name, resp.status)
                data = json.loads(raw)
                assert data["success"], (name, data.get("code"))
                check(name, data["data"])
                if name == "history":
                    snapshot = data["data"]["snapshot"]
                elif name == "history_next":
                    assert data["data"]["snapshot"] == snapshot
                if name == "events":
                    cases["events_next"][1]["cursor"] = data["data"]["page"]["next_cursor"]
                if i:
                    results[name].append(duration)
        conn.close()
        for name, values in results.items():
            if values:
                print(name, "n",len(values), "p50 p95 p99 ms", [sorted(values)[math.ceil(len(values)*x)-1]
                                                                  for x in (.5, .95, .99)])
        if args.mode == "after" and not args.v1:
            subprocess.run([str(WORK / "client/check")], check=True, timeout=90,
                           input=f"{port}\n{pat}\n{ts}\n", text=True, env={"GOMAXPROCS":"2"})
        if args.rounds:
            (WORK / ("v1.json" if args.v1 else f"{args.mode}.json")).write_text(json.dumps(results))
    print("all comparisons passed", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=["seed", "verify", "before", "after", "older-account"])
    parser.add_argument("--rounds", type=int, default=10)
    parser.add_argument("--v1", action="store_true", help="test the new statistics routes only")
    args = parser.parse_args()
    if args.rounds < 0 or (args.v1 and args.mode != "after"):
        parser.error("use non-negative rounds and --v1 only with after")
    if not __debug__ or (args.mode not in ("verify", "older-account") and socket.if_nameindex() != [(1, "lo")]):
        raise SystemExit("run with checks enabled in an isolated loopback-only network")
    os.umask(0o077)
    with tempfile.TemporaryDirectory(dir=WORK) as wd:
        if args.mode == "seed":
            seed(wd)
        elif args.mode == "verify":
            verify_rollup()
        elif args.mode == "older-account":
            add_unrelated_history()
        else:
            compare(args, wd)

#!/usr/bin/env python3
"""Independent stability probe for Xtream Codes IPTV accounts you own.

  probe.py run    --accounts accounts.json --label fr-vps --out results/run-1000.jsonl
  probe.py report results/*.jsonl [--json]

`run` takes one channel from each of N evenly spread categories per account,
reads 15 s of its MPEG-TS stream and records time to first data, throughput,
stalls (gaps > 1.5 s between data), the longest gap and MPEG-TS continuity
errors. The same seed picks the same channels every run, so runs made at
different times of day are directly comparable. Only the panel API and the
stream are used; credentials are never written to the result files.
"""
import argparse, collections, datetime, glob, json, os, random, re, statistics, sys, threading, time
import requests

UA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36"
# channels that are often offline by design are sampled but reported separately
EVENT_RE = re.compile(r"ppv|event|dazn|fixture|bally|magenta|flo|prime|league|f1|formula|sport|football|fight|ufc|box|nba|nfl|dart|live|24/7|vip", re.I)
SKIP_RE = re.compile(r"backup|test|vod|event|ppv|\bna\b|#{3,}|^\s*[=*\-~]{3,}", re.I)
STALL_GAP = 1.5


def load_accounts(path):
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def panel(acct, action=None, timeout=120):
    last = None
    for host in acct["hosts"]:
        try:
            q = {"username": acct["user"], "password": acct["pass"]}
            if action:
                q["action"] = action
            r = requests.get(f"http://{host}/player_api.php", params=q, headers={"User-Agent": UA}, timeout=timeout)
            if r.status_code == 200:
                acct["_host"] = host
                return r.json()
            last = f"{host}: HTTP {r.status_code}"
        except Exception as e:  # noqa: BLE001
            last = f"{host}: {type(e).__name__}"
    raise RuntimeError(last)


def catalog(name, acct, cache_dir, ttl=86400):
    os.makedirs(cache_dir, exist_ok=True)
    path = os.path.join(cache_dir, f"catalog_{name}.json")
    if os.path.exists(path) and time.time() - os.path.getmtime(path) < ttl:
        data = json.load(open(path, encoding="utf-8"))
        panel(acct)  # find a working host (one cheap request)
        return data
    info = panel(acct)
    time.sleep(2)
    cats = panel(acct, "get_live_categories")
    time.sleep(2)
    streams = panel(acct, "get_live_streams")
    data = {"cats": cats, "streams": streams, "exp": (info.get("user_info") or {}).get("exp_date")}
    json.dump(data, open(path, "w", encoding="utf-8"), ensure_ascii=False)
    os.chmod(path, 0o600)
    return data


def pick_samples(data, n_cats, seed):
    cats = sorted(data["cats"], key=lambda c: c["category_name"])
    step = max(1, len(cats) // n_cats)
    by = collections.defaultdict(list)
    for s in data["streams"]:
        by[str(s["category_id"])].append(s)
    rnd = random.Random(seed)
    out = []
    for c in cats[::step]:
        pool = [s for s in by.get(str(c["category_id"]), []) if not SKIP_RE.search(s["name"])]
        if pool:
            out.append((c["category_name"], rnd.choice(pool)))
    return out


def ts_stats(buf):
    """Return (continuity_errors, sync_errors) for an MPEG-TS byte string."""
    last, cc_err, sync_err = {}, 0, 0
    for i in range(len(buf) // 188):
        o = i * 188
        if buf[o] != 0x47:
            sync_err += 1
            continue
        pid = ((buf[o + 1] & 0x1F) << 8) | buf[o + 2]
        afc = (buf[o + 3] >> 4) & 3
        cc = buf[o + 3] & 0xF
        if pid == 0x1FFF or not (afc & 1):
            continue
        disc = bool(afc & 2 and buf[o + 4] > 0 and buf[o + 5] & 0x80)
        if pid in last and not disc and cc != (last[pid] + 1) & 0xF and cc != last[pid]:
            cc_err += 1
        last[pid] = cc
    return cc_err, sync_err


def probe_stream(acct, stream_id, secs):
    url = f"http://{acct['_host']}/live/{acct['user']}/{acct['pass']}/{stream_id}.ts"
    rec, buf, times = {}, bytearray(), []
    t0 = time.time()
    try:
        r = requests.get(url, headers={"User-Agent": UA}, stream=True, timeout=(10, 12))
        rec["status"] = r.status_code
        if r.status_code != 200:
            rec["ok"] = False
            r.close()
            return rec
        first = None
        for chunk in r.iter_content(16384):
            now = time.time()
            if first is None:
                first = now
                rec["ttfb"] = round(now - t0, 2)
            buf += chunk
            times.append(now)
            if now - first >= secs:
                break
        r.close()
        dur = times[-1] - times[0] if len(times) > 1 else 0
        gaps = [b - a for a, b in zip(times, times[1:])]
        cc, sy = ts_stats(bytes(buf))
        rec.update(ok=len(buf) > 100000, secs=round(dur, 1), mbps=round(len(buf) * 8 / 1e6 / dur, 2) if dur else 0,
                   stalls=sum(1 for g in gaps if g > STALL_GAP), maxgap=round(max(gaps), 2) if gaps else 0,
                   cc_err=cc, sync_err=sy, early=dur < secs * 0.9)
    except Exception as e:  # noqa: BLE001
        rec.update(ok=False, error=f"{type(e).__name__}: {str(e)[:60]}")
    return rec


def busy(url, token):
    """Optional: skip an account that the proxy says is in use right now."""
    try:
        r = requests.get(url, headers={"Authorization": f"Bearer {token}"} if token else {}, timeout=10).json()
        return {a["username"] for a in r["accounts"] if a["active_cons"] >= 1}
    except Exception:  # noqa: BLE001
        return set()


def cmd_run(a):
    accounts = load_accounts(a.accounts)
    if a.wait_until:
        h, m = map(int, a.wait_until.split(":"))
        now = datetime.datetime.now()
        t = now.replace(hour=h, minute=m, second=0, microsecond=0)
        if t <= now:
            t += datetime.timedelta(days=1)
        time.sleep((t - now).total_seconds())
    os.makedirs(os.path.dirname(os.path.abspath(a.out)), exist_ok=True)
    out, lock = open(a.out, "a", encoding="utf-8"), threading.Lock()
    token = open(a.busy_token_file).read().strip() if a.busy_token_file else None
    run_id = os.path.splitext(os.path.basename(a.out))[0]

    def write(rec):
        rec.update(prov=rec.get("prov"), run=run_id, vantage=a.label, t=time.strftime("%H:%M:%S"))
        with lock:
            out.write(json.dumps(rec, ensure_ascii=False) + "\n")
            out.flush()

    def worker(name, acct):
        data = catalog(name, acct, a.cache)
        for cat, s in pick_samples(data, a.cats, a.seed):
            if a.busy_url and acct["user"] in busy(a.busy_url, token):
                write({"prov": name, "cat": cat, "skipped": "account busy"})
                time.sleep(a.pause)
                continue
            rec = probe_stream(acct, s["stream_id"], a.secs)
            rec.update(prov=name, cat=cat, ch=s["name"][:40])
            write(rec)
            time.sleep(a.pause)

    ths = [threading.Thread(target=worker, args=(n, ac)) for n, ac in accounts.items()]
    for t in ths:
        t.start()
    for t in ths:
        t.join()
    out.write('{"done":true}\n')
    out.close()


def summarize(rows):
    a = [r for r in rows if "skipped" not in r]
    reg = [r for r in a if not EVENT_RE.search(f"{r.get('cat', '')} {r.get('ch', '')}")]
    ok = [r for r in reg if r.get("ok")]
    mean = lambda k: round(statistics.mean(r[k] for r in ok), 2) if ok else None  # noqa: E731
    return {"channels": len(reg), "ok": len(ok), "ok_pct": round(100 * len(ok) / len(reg)) if reg else None,
            "ttfb": mean("ttfb"), "mbps": mean("mbps"), "stalls": mean("stalls"),
            "maxgap": max((r["maxgap"] for r in ok), default=None), "cc_err": sum(r["cc_err"] for r in ok),
            "skipped": sum(1 for r in rows if "skipped" in r)}


def cmd_report(a):
    rows = []
    for pat in a.files:
        for f in glob.glob(pat):
            rows += [json.loads(l) for l in open(f, encoding="utf-8") if '"prov"' in l]
    runs = sorted({r.get("run", "?") for r in rows})
    provs = sorted({r["prov"] for r in rows})
    result = {p: {run: summarize([r for r in rows if r["prov"] == p and r.get("run", "?") == run]) for run in runs} for p in provs}
    if a.json:
        print(json.dumps(result, indent=1))
        return
    print("| Server | Run | OK / channels | Time to first data | Mbit/s | Stalls per 15 s | Longest pause | TS errors |")
    print("|---|---|---|---|---|---|---|---|")
    for p in provs:
        for run in runs:
            s = result[p][run]
            if s["channels"]:
                print(f"| {p} | {run} | {s['ok']}/{s['channels']} ({s['ok_pct']}%) | {s['ttfb']} s | {s['mbps']} | {s['stalls']} | {s['maxgap']} s | {s['cc_err']} |")


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    r = sub.add_parser("run")
    r.add_argument("--accounts", required=True)
    r.add_argument("--label", default="vps", help="where you measure from, e.g. cz-home or fr-vps")
    r.add_argument("--out", required=True)
    r.add_argument("--cats", type=int, default=45)
    r.add_argument("--secs", type=int, default=15)
    r.add_argument("--pause", type=int, default=6)
    r.add_argument("--seed", type=int, default=1234)
    r.add_argument("--cache", default="cache")
    r.add_argument("--wait-until", help="HH:MM local time")
    r.add_argument("--busy-url")
    r.add_argument("--busy-token-file")
    r.set_defaults(fn=cmd_run)
    p = sub.add_parser("report")
    p.add_argument("files", nargs="+")
    p.add_argument("--json", action="store_true")
    p.set_defaults(fn=cmd_report)
    args = ap.parse_args()
    args.fn(args)


if __name__ == "__main__":
    sys.exit(main())

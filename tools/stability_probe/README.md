# stability_probe

Independent, repeatable stability measurement for Xtream Codes accounts **you own**.

```bash
cp accounts.example.json accounts.json        # fill in; accounts.json is git-ignored (chmod 600)
python3 probe.py run --accounts accounts.json --label cz-home --out results/run-1000.jsonl --wait-until 10:00
python3 probe.py report 'results/*.jsonl'     # markdown table, or --json
```

What a run does: for every account it takes one channel from each of 45 evenly spread categories
(same seed every time, so runs are comparable), reads 15 s of the MPEG-TS stream and records
time to first data, Mbit/s, stalls (gaps > 1.5 s), the longest gap and TS continuity errors.
Event/PPV/sport channels are sampled but reported separately because they are often offline by design.

Good practice for numbers you want to publish:
- measure at several times of day and over at least a week; keep every run file;
- say where you measured from (`--label`); results from one network do not hold for another country/ISP;
- one connection per account is used at a time; use `--busy-url` with the proxy's `/api/accounts`
  to skip an account that is in use at the moment;
- never publish credentials, stream URLs or channel names, only the aggregated table.

Files: `accounts.json`, `cache/` (catalog cache) and `results/` are git-ignored.

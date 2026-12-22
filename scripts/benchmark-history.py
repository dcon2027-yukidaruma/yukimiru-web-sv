#!/usr/bin/env python3
"""Seed and benchmark an isolated MariaDB/Go API using rpi-emulator samples."""

import argparse
import concurrent.futures
import datetime as dt
import hashlib
import json
import math
from pathlib import Path
import statistics
import threading
import time
from urllib.parse import urlencode, urlsplit
from urllib.request import urlopen

DEVICE = 'load-lab'
SOURCE = 'simulation'
START = dt.datetime(2026, 1, 1, tzinfo=dt.timezone.utc)


def seed(args):
    fixtures = [json.loads(p.read_text())['readings'] for p in sorted(args.fixtures.glob('*.json'))]
    if not fixtures:
        raise SystemExit('generate JSON fixtures with rpi-emulator simulate first')
    print('START TRANSACTION;')
    for offset in range(0, args.rows, 500):
        values = []
        for i in range(offset, min(offset + 500, args.rows)):
            observed = START + dt.timedelta(seconds=80 * i)
            # Hex literals preserve arbitrary sensor errors without SQL escaping.
            body = json.dumps(fixtures[i % len(fixtures)], ensure_ascii=False).encode().hex()
            values.append(f"('{DEVICE}','{SOURCE}','{observed:%Y-%m-%d %H:%M:%S}',CONVERT(0x{body} USING utf8mb4))")
        print('INSERT INTO readings (device_id,source,observed_at,readings) VALUES ' + ',\n'.join(values) + ';')
        print('COMMIT; START TRANSACTION;')
    print('COMMIT;')


def run(args):
    origin = urlsplit(args.url)
    if origin.scheme != 'http' or origin.hostname not in {'127.0.0.1', 'localhost', '::1'}:
        raise SystemExit('benchmark target must be a local, isolated API')
    gate = threading.Barrier(min(args.requests, args.concurrency))

    def query(i):
        params = {'device_id': DEVICE, 'source': SOURCE, 'metric': 'am2302:temperature_c'}
        if args.distinct:
            params['start'] = (START + dt.timedelta(days=i % 30)).date().isoformat()
            params['state'] = ['all', 'ok', 'missing', 'read_error'][i % 4]
        if i < gate.parties:
            gate.wait(timeout=10)
        begin = time.monotonic()
        try:
            with urlopen(args.url.rstrip('/') + '/api/v1/history/view?' + urlencode(params), timeout=60) as response:
                body = json.load(response)
                body.pop('server_time', None)
                digest = hashlib.sha256(json.dumps(body, sort_keys=True).encode()).hexdigest()
                return ((time.monotonic() - begin) * 1000, response.status, digest)
        except Exception as exc:
            return ((time.monotonic() - begin) * 1000, getattr(exc, 'code', 0), None)

    start = time.monotonic()
    with concurrent.futures.ThreadPoolExecutor(max_workers=args.concurrency) as executor:
        results = list(executor.map(query, range(args.requests)))
    elapsed = time.monotonic() - start
    times = sorted(result[0] for result in results)
    success = sum(result[1] == 200 for result in results)
    print(json.dumps({
        'requests': args.requests, 'concurrency': args.concurrency, 'distinct': args.distinct,
        'success': success, 'p50_ms': round(statistics.median(times), 2),
        'p95_ms': round(times[math.ceil(len(times) * .95) - 1], 2),
        'max_ms': round(times[-1], 2), 'requests_per_second': round(args.requests / elapsed, 2),
        'response_hashes': sorted({result[2] for result in results if result[2]}),
    }))
    if success != args.requests:
        raise SystemExit(1)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(required=True)
    seed_parser = commands.add_parser('seed')
    seed_parser.add_argument('--fixtures', type=Path, required=True)
    seed_parser.add_argument('--rows', type=int, default=60000)
    seed_parser.set_defaults(func=seed)
    run_parser = commands.add_parser('run')
    run_parser.add_argument('--url', default='http://127.0.0.1:8080')
    run_parser.add_argument('--requests', type=int, default=32)
    run_parser.add_argument('--concurrency', type=int, default=32)
    run_parser.add_argument('--distinct', action='store_true')
    run_parser.set_defaults(func=run)
    args = parser.parse_args()
    if any(getattr(args, option, 1) < 1 for option in ('rows', 'requests', 'concurrency')):
        parser.error('rows, requests and concurrency must be positive')
    args.func(args)


if __name__ == '__main__':
    main()

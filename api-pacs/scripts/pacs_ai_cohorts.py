#!/usr/bin/env python3
"""Research cohort client for PACS-AI (Python standard library only).

Lists the research cohorts of your workspace and downloads a cohort's
pseudonymised JSON Lines export to a file. See docs/research-cohorts.md.

Environment:
  PACS_AI_BASE_URL  API base URL, e.g. https://pacs.example.org/api (the
                    script appends /v1/inference/research/cohorts).
  PACS_AI_TOKEN     Bearer token of an account holding research.cohorts.
                    Never put it on the command line or in a file in git.
  PACS_AI_ALLOW_HTTP=1  allow a plain-http base URL (local testing only).

Examples:
  pacs_ai_cohorts.py list
  pacs_ai_cohorts.py show <cohort-id>
  pacs_ai_cohorts.py export <cohort-id> --out cohort.jsonl [--version 2|live] [--no-results]
"""

import argparse
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request

COHORTS_PATH = "/v1/inference/research/cohorts"
TIMEOUT_SECONDS = 600
CHUNK = 1 << 16


def fail(message, code=1):
    print("error: " + message, file=sys.stderr)
    sys.exit(code)


def settings():
    base = os.environ.get("PACS_AI_BASE_URL", "").strip().rstrip("/")
    token = os.environ.get("PACS_AI_TOKEN", "").strip()
    if not base or not token:
        fail("set PACS_AI_BASE_URL and PACS_AI_TOKEN")
    scheme = urllib.parse.urlsplit(base).scheme
    if scheme != "https" and not (scheme == "http" and os.environ.get("PACS_AI_ALLOW_HTTP") == "1"):
        fail("PACS_AI_BASE_URL must be https (set PACS_AI_ALLOW_HTTP=1 for local testing)")
    return base, token


def request(base, token, path, query=None):
    url = base + COHORTS_PATH + path
    if query:
        url += "?" + urllib.parse.urlencode(query)
    req = urllib.request.Request(url, headers={"Authorization": "Bearer " + token, "Accept": "application/json, application/x-ndjson"})
    try:
        return urllib.request.urlopen(req, timeout=TIMEOUT_SECONDS)
    except urllib.error.HTTPError as error:
        detail = ""
        try:
            body = json.loads(error.read().decode("utf-8"))
            detail = " %s: %s" % (body.get("errorCode", ""), body.get("message", ""))
        except (ValueError, UnicodeDecodeError, AttributeError):
            pass
        fail("HTTP %d%s" % (error.code, detail))
    except urllib.error.URLError as error:
        fail("cannot reach %s: %s" % (base, error.reason))


def read_data(response):
    try:
        return json.loads(response.read().decode("utf-8")).get("data")
    except (ValueError, UnicodeDecodeError) as error:
        fail("unreadable answer: %s" % error)


def cohort_id(value):
    value = value.strip()
    if len(value) != 36 or any(c not in "0123456789abcdefABCDEF-" for c in value):
        raise argparse.ArgumentTypeError("a cohort ID is a UUID")
    return value


def command_list(args):
    base, token = settings()
    cohorts = read_data(request(base, token, "")) or []
    if args.json:
        print(json.dumps(cohorts, indent=2))
        return
    print("%-36s  %-8s  %7s  %7s  %s" % ("ID", "KIND", "STUDIES", "VERSION", "NAME"))
    for cohort in cohorts:
        studies = cohort.get("studyCount") if cohort.get("kind") == "studies" else "-"
        version = cohort.get("latestVersion") or "live"
        print("%-36s  %-8s  %7s  %7s  %s" % (cohort.get("id"), cohort.get("kind"), studies, version, cohort.get("name")))


def command_show(args):
    base, token = settings()
    print(json.dumps(read_data(request(base, token, "/" + args.cohort_id)), indent=2))


def command_export(args):
    base, token = settings()
    query = {}
    if args.version:
        query["version"] = args.version
    if args.no_results:
        query["results"] = "false"
    response = request(base, token, "/%s/export.jsonl" % args.cohort_id, query)
    partial = args.out + ".part"
    last = b""
    size = 0
    with open(partial, "wb") as handle:
        while True:
            chunk = response.read(CHUNK)
            if not chunk:
                break
            handle.write(chunk)
            size += len(chunk)
            last = (last + chunk)[-CHUNK:]
    lines = [line for line in last.split(b"\n") if line.strip()]
    try:
        summary = json.loads(lines[-1].decode("utf-8")) if lines else {}
    except (ValueError, UnicodeDecodeError):
        summary = {}
    if summary.get("record") != "summary":
        fail("the export was cut short (no summary line); partial file kept at %s" % partial)
    os.replace(partial, args.out)
    print("wrote %s (%d bytes): %d lines, %d exams, cohort %s version %s%s" % (
        args.out, size, summary.get("rows", 0), summary.get("exams", 0), summary.get("cohort_id"),
        summary.get("cohort_version"), ", TRUNCATED at the export bounds" if summary.get("truncated") else ""))
    if summary.get("truncated"):
        sys.exit(3)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    listing = commands.add_parser("list", help="list the workspace's cohorts")
    listing.add_argument("--json", action="store_true", help="print the raw JSON")
    listing.set_defaults(run=command_list)
    show = commands.add_parser("show", help="show one cohort and its frozen versions")
    show.add_argument("cohort_id", type=cohort_id)
    show.set_defaults(run=command_show)
    export = commands.add_parser("export", help="download a cohort's JSON Lines export")
    export.add_argument("cohort_id", type=cohort_id)
    export.add_argument("--out", required=True, help="output file (written via <out>.part, renamed when complete)")
    export.add_argument("--version", help="frozen version number or 'live' (default: latest frozen, else live)")
    export.add_argument("--no-results", action="store_true", help="leave the stored model results out")
    export.set_defaults(run=command_export)
    args = parser.parse_args(argv)
    args.run(args)


if __name__ == "__main__":
    main()

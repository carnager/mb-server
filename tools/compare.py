#!/usr/bin/env python3
"""Compare saved musicbrainz.org answers with those of a running mb-server.

usage: compare.py OFFICIAL.json URL [...more pairs]

Lists come back in a slightly different order when entries tie, so differences
that disappear after sorting are reported separately as "order only".
"""
import collections
import json
import sys
import urllib.request

IGNORE = {"collections"}  # not part of the public dumps


def diff(a, b, path, out):
    if isinstance(a, dict) and isinstance(b, dict):
        for k in sorted(a.keys() | b.keys()):
            if k in IGNORE:
                continue
            p = f"{path}.{k}"
            if k not in b:
                out.append((p, "missing here", a[k]))
            elif k not in a:
                out.append((p, "only here", b[k]))
            else:
                diff(a[k], b[k], p, out)
    elif isinstance(a, list) and isinstance(b, list):
        if a == b:
            return
        key = lambda v: json.dumps(v, sort_keys=True)
        if sorted(map(key, a)) == sorted(map(key, b)):
            out.append((path + "[]", "order only", None))
            return
        ident = lambda v: str(v.get("id") or [v.get("type-id"), v.get("direction"), (v.get(v.get("target-type")) or {}).get("id"),
            v.get("begin"), v.get("attributes")] if "target-type" in v else v.get("id") or v.get("name")) if isinstance(v, dict) else str(v)
        da, db = {ident(v): v for v in a}, {ident(v): v for v in b}
        for k in da.keys() - db.keys():
            out.append((path + "[]", "missing here", k))
        for k in db.keys() - da.keys():
            out.append((path + "[]", "only here", k))
        for k in da.keys() & db.keys():
            diff(da[k], db[k], path + "[]", out)
        both = da.keys() & db.keys()
        if [k for k in map(ident, a) if k in both] != [k for k in map(ident, b) if k in both]:
            out.append((path + "[]", "order only", None))
    elif a != b:
        out.append((path, "differs", f"{a!r} / {b!r}"))


total = 0
for official, url in zip(sys.argv[1::2], sys.argv[2::2]):
    with urllib.request.urlopen(url) as r:
        ours = json.load(r)
    out = []
    diff(json.load(open(official)), ours, "", out)
    groups = collections.defaultdict(list)
    for path, kind, detail in out:
        groups[path, kind].append(detail)
    print(f"{official.rsplit('/', 1)[-1]}: {len(out)} differences")
    for (path, kind), details in sorted(groups.items()):
        print(f"   {len(details):4} {kind:13} {path}  {str(details[0])[:110] if details[0] is not None else ''}")
    total += len(out)
sys.exit(total > 0)

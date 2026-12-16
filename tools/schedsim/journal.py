"""Parse hitl-reserved lifecycle journals (journalctl -u hitl-reserved, one file per host,
*.txt in a directory) into reservations (json). Usage: journal.py <dir> <out.json>"""
import re, sys, json, glob, os
from datetime import datetime
R = {}
ts_re = re.compile(r'^(\S+) (\S+) ')
for f in sorted(glob.glob(sys.argv[1] + '/*.txt')):
    for line in open(f):
        m = ts_re.match(line)
        if not m: continue
        t = datetime.fromisoformat(m.group(1)).timestamp(); host = m.group(2)
        i = re.search(r'id=([0-9a-f]{16})', line)
        if not i: continue
        r = R.setdefault(i.group(1), {'id': i.group(1), 'host': host})
        if ' reserve: ' in line:
            r['reserve'] = t
            o = re.search(r'owner="([^"]*)"', line); r['owner'] = o.group(1) if o else ''
            c = re.search(r'class=(\S+)', line); r['cls'] = c.group(1) if c else ''
            r['caps'] = (re.search(r'caps=\[([^\]]*)\]', line) or [None, ''])[1]
            r['type'] = (re.search(r'type="([^"]*)"', line) or [None, ''])[1]
            r['unitreq'] = (re.search(r' unit="([^"]*)"', line) or [None, ''])[1]
        elif ' reconcile: ' in line and ' active ' in line:
            r['active'] = t
            u = re.search(r'unit=(\S+)', line); r['unit'] = u.group(1) if u else ''
        elif ' release: ' in line:
            r['release'] = t
            r['reason'] = (re.search(r'reason="([^"]*)"', line) or [None, ''])[1]
            r['wasActive'] = 'wasActive=true' in line
json.dump(list(R.values()), open(sys.argv[2], 'w'))
print(len(R))

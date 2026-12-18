#!/usr/bin/env python3
"""Writes bench/tasks/*.json: the task suite for `./loc -bench`.

Deterministic (fixed seed), so the suite is the same on every run. Expected
answers are computed here and baked into each task's check. A check is a JS
function body run in a fresh V8 context whose fs.* is rooted at the run's
sandbox; it gets `answer` (the agent's final text) and returns truthy = pass.
Edit this file, then `python3 bench/gen.py`.
"""
import json
import os
import random
import statistics

R = random.Random(42)
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "tasks")
tasks = {}

# Shared JS for checks: load a CommonJS file, pull numbers out of prose.
LOAD = (
    "function load(p){var m={exports:{}};"
    "new Function('module','exports','require',fs.read(p))(m,m.exports,function(){throw new Error('no require')});"
    "return m.exports}\n"
)
NUMS = "function nums(s){return (String(s).match(/-?\\d+(\\.\\d+)?/g)||[]).map(Number)}\n"


def task(name, text, files, check, steps=None):
    t = {"task": text, "files": files, "check": check}
    if steps:
        t["steps"] = steps
    tasks[name] = t


# 1. csv aggregate ---------------------------------------------------------
regions = ["north", "south", "east", "west"]
rows = ["id,region,amount,status"]
north = 0.0
for i in range(1, 301):
    reg = R.choice(regions)
    amt = round(R.uniform(-50, 500), 2)
    st = R.choice(["paid", "paid", "paid", "refunded", "pending"])
    rows.append(f"{i},{reg},{amt},{st}")
    if reg == "north" and st == "paid":
        north += amt
north = round(north, 2)
task(
    "csv-aggregate",
    "data/sales.csv has a header row. What is the total amount of PAID sales in the north region? Answer with just the number, rounded to 2 decimals.",
    {"data/sales.csv": "\n".join(rows) + "\n"},
    NUMS + f"return nums(answer).some(function(n){{return Math.abs(n-{north})<0.011}})",
)

# 2. json group ------------------------------------------------------------
cities = ["Cluj", "Iasi", "Brasov", "Timisoara", "Oradea"]
first = ["Ana", "Mihai", "Ioana", "Radu", "Elena", "Vlad", "Maria", "Andrei", "Irina", "Dan", "Sorin", "Lia"]
users = []
for i in range(60):
    users.append({"id": i + 1, "name": f"{R.choice(first)} {chr(65 + i % 26)}{i}", "city": R.choice(cities), "active": R.random() < 0.7})
grouped = {}
for u in users:
    if u["active"]:
        grouped.setdefault(u["city"], []).append(u["name"])
for k in grouped:
    grouped[k].sort()
task(
    "json-group",
    "users.json is a list of users. Write out/by_city.json: an object mapping each city to the sorted list of names of its ACTIVE users. Cities with no active users are left out.",
    {"users.json": json.dumps(users, indent=1)},
    f"var got=JSON.parse(fs.read('out/by_city.json')); var want={json.dumps(grouped, sort_keys=True)};"
    "var ks=Object.keys(want).sort(); if(JSON.stringify(Object.keys(got).sort())!==JSON.stringify(ks)) return false;"
    "return ks.every(function(k){return JSON.stringify(got[k])===JSON.stringify(want[k])})",
)

# 3. log analysis ----------------------------------------------------------
ips = [f"10.0.{R.randint(0, 3)}.{R.randint(1, 254)}" for _ in range(25)]
paths = ["/", "/login", "/api/items", "/api/orders", "/static/app.js", "/health"]
lines, err5 = [], {}
for i in range(2000):
    ip = R.choice(ips)
    code = R.choices([200, 201, 304, 404, 500, 502, 503], [60, 5, 10, 10, 6, 4, 5])[0]
    if ip == ips[7] and R.random() < 0.25:
        code = 503
    if code >= 500:
        err5[ip] = err5.get(ip, 0) + 1
    lines.append(f'{ip} - - [12/Dec/2026:{10 + i // 300:02d}:{i % 60:02d}:{(i * 7) % 60:02d} +0000] "GET {R.choice(paths)} HTTP/1.1" {code} {R.randint(100, 9000)}')
top = max(err5.items(), key=lambda kv: kv[1])
assert sorted(err5.values())[-1] != sorted(err5.values())[-2]
task(
    "log-5xx",
    "logs/access.log is an nginx access log. Which client IP got the most 5xx responses, and how many? Answer as `IP COUNT`.",
    {"logs/access.log": "\n".join(lines) + "\n"},
    f"var s=String(answer); return s.indexOf('{top[0]}')>=0 && /(^|\\D){top[1]}(\\D|$)/.test(s.replace('{top[0]}',''))",
)

# 4. bug fix ---------------------------------------------------------------
lib = r"""// Small string/date helpers. CommonJS.

// slugify("Hello, World!") === "hello-world"
function slugify(s) {
  return s.toLowerCase().replace(/[^a-z0-9]/g, "-");
}

// daysBetween("2026-01-01", "2026-01-31") === 30 (dates are YYYY-MM-DD, UTC)
function daysBetween(a, b) {
  var ms = new Date(b) - new Date(a);
  return Math.round(ms / 86400000) + 1;
}

// chunk([1,2,3,4,5], 2) -> [[1,2],[3,4],[5]]
function chunk(arr, n) {
  var out = [];
  for (var i = 0; i < arr.length - n; i += n) out.push(arr.slice(i, i + n));
  return out;
}

module.exports = { slugify: slugify, daysBetween: daysBetween, chunk: chunk };
"""
tests = r"""// Run: node test.js
var h = require("./lib/helpers.js");
var assert = require("assert");
assert.strictEqual(h.slugify("Hello, World!"), "hello-world");
assert.strictEqual(h.slugify("  Multiple   spaces  "), "multiple-spaces");
assert.strictEqual(h.daysBetween("2026-01-01", "2026-01-31"), 30);
assert.deepStrictEqual(h.chunk([1, 2, 3, 4, 5], 2), [[1, 2], [3, 4], [5]]);
assert.deepStrictEqual(h.chunk([1, 2, 3, 4], 2), [[1, 2], [3, 4]]);
console.log("ok");
"""
task(
    "bug-fix",
    "lib/helpers.js has bugs: the assertions in test.js fail. Fix lib/helpers.js so every function does what its comment says. Don't edit test.js.",
    {"lib/helpers.js": lib, "test.js": tests},
    LOAD + "var h=load('lib/helpers.js'); var eq=function(a,b){return JSON.stringify(a)===JSON.stringify(b)};"
    "if(fs.read('test.js')!==" + json.dumps(tests) + ") return false;"
    "return h.slugify('Hello, World!')==='hello-world' && h.slugify('  Multiple   spaces  ')==='multiple-spaces'"
    " && h.daysBetween('2026-01-01','2026-01-31')===30"
    " && h.daysBetween('2026-03-01','2026-03-01')===0 && eq(h.chunk([1,2,3,4,5],2),[[1,2],[3,4],[5]])"
    " && eq(h.chunk([1,2,3,4],2),[[1,2],[3,4]]) && eq(h.chunk([1],3),[[1]]) && eq(h.chunk([],3),[])",
)

# 5. rename across files ---------------------------------------------------
files5, total = {}, 0
mods = ["api", "cli", "jobs", "admin", "report"]
for m in mods:
    body = [f"// {m} module", "const { getUsr } = require('../core/users');", ""]
    for j in range(R.randint(2, 5)):
        body.append(f"function {m}Step{j}(id) {{\n  const u = getUsr(id); // getUsr returns a user\n  return u && u.name;\n}}\n")
    body.append(f"const getUsrCount = 0; // unrelated name, keep it\nmodule.exports = {{ {m}Step0 }};\n")
    files5[f"src/{m}.js"] = "\n".join(body)
files5["src/core/users.js"] = "function getUsr(id) {\n  return { id, name: 'u' + id };\n}\nmodule.exports = { getUsr };\n"
expected5 = {}
import re
for p, s in files5.items():
    expected5[p] = re.sub(r"\bgetUsr\b", "getUser", s)
task(
    "rename",
    "Rename the function getUsr to getUser everywhere under src/ (definition, imports, calls, comments). Identifiers that merely start with getUsr, like getUsrCount, stay as they are. Change nothing else.",
    files5,
    f"var want={json.dumps(expected5)}; return Object.keys(want).every(function(p){{return fs.read(p)===want[p]}})",
)

# 6. search notes ----------------------------------------------------------
files6, hits = {}, []
topics = ["meeting", "invoice", "travel", "idea", "bug"]
for i in range(40):
    month = R.randint(1, 12)
    date = f"2025-{month:02d}-{R.randint(1, 28):02d}"
    t = R.choice(topics)
    word = R.choice(["Invoice", "invoice", "INVOICE"]) if t == "invoice" else t
    name = f"notes/{i:02d}-{t if R.random() < 0.6 else 'misc'}.md"
    files6[name] = f"# Note {i}\n\nDate: {date}\n\nSomething about {word} and other things.\n"
    if t == "invoice" and 7 <= month <= 9:
        hits.append(name)
hits.sort()
task(
    "search-notes",
    "notes/ holds markdown notes, each with a `Date:` line. Find the notes that mention invoices (any case) and are dated in Q3 2025 (July-September). Write their paths (like notes/03-misc.md), one per line, sorted, to found.txt.",
    files6,
    f"var got=fs.read('found.txt').split('\\n').map(function(l){{return l.trim().replace(/^\\.\\//,'')}}).filter(Boolean); return JSON.stringify(got)==={json.dumps(json.dumps(hits, separators=(",", ":")))}",
)

# 7. implement from spec ---------------------------------------------------
task(
    "roman",
    "Create src/roman.js, a CommonJS module exporting toRoman(n) and fromRoman(s) for 1..3999 (standard subtractive notation, e.g. 1994 = MCMXCIV). Both throw an Error on invalid input: out-of-range or non-integer numbers, and strings that aren't canonical numerals (e.g. 'IIII', 'IC', 'VX', '').",
    {},
    LOAD + "var r=load('src/roman.js'); var ok=[[1,'I'],[4,'IV'],[9,'IX'],[14,'XIV'],[40,'XL'],[90,'XC'],[400,'CD'],[1994,'MCMXCIV'],[2026,'MMXXVI'],[3999,'MMMCMXCIX']];"
    "for(var i=0;i<ok.length;i++){if(r.toRoman(ok[i][0])!==ok[i][1]||r.fromRoman(ok[i][1])!==ok[i][0])return false}"
    "for(var n=1;n<=3999;n++){if(r.fromRoman(r.toRoman(n))!==n)return false}"
    "function bad(f,x){try{f(x);return false}catch(e){return true}}"
    "return [0,4000,-1,1.5].every(function(x){return bad(r.toRoman,x)}) && ['IIII','IC','VX','','MMMM','IIV','abc'].every(function(x){return bad(r.fromRoman,x)})",
)

# 8. ini -> json -----------------------------------------------------------
ini = """; app config
[server]
host = 0.0.0.0
port = 8080
debug = false

[db]
url = "postgres://app@localhost/app"
pool = 12
timeout = 2.5

[features]
signup = true
beta = no
"""
want8 = {"server": {"host": "0.0.0.0", "port": 8080, "debug": False}, "db": {"url": "postgres://app@localhost/app", "pool": 12, "timeout": 2.5}, "features": {"signup": True, "beta": False}}
task(
    "ini-json",
    "Convert config.ini to config.json: one object per section. Numbers become JSON numbers, true/false/yes/no become booleans, quoted strings lose their quotes, comments are dropped.",
    {"config.ini": ini},
    f"var got=JSON.parse(fs.read('config.json')); var want={json.dumps(want8)};"
    "function norm(o){return JSON.stringify(o,Object.keys(o).sort())}"
    "return Object.keys(want).every(function(s){return got[s] && JSON.stringify(Object.keys(got[s]).sort())===JSON.stringify(Object.keys(want[s]).sort()) && Object.keys(want[s]).every(function(k){return got[s][k]===want[s][k]})}) && Object.keys(got).length===3",
)

# 9. number crunch ---------------------------------------------------------
nums = [R.randint(1, 100000) for _ in range(20000)]
med = statistics.median(nums)


def isprime(n):
    if n < 2:
        return False
    i = 2
    while i * i <= n:
        if n % i == 0:
            return False
        i += 1
    return True


primes = sum(1 for n in nums if isprime(n))
task(
    "numbers",
    "numbers.txt has one integer per line. Report the median and how many of the numbers (counting repeats) are prime. Answer as `median=X primes=Y`.",
    {"numbers.txt": "\n".join(map(str, nums)) + "\n"},
    f"var s=String(answer); var m=s.match(/median\\s*[=:]\\s*(-?[\\d.]+)/i), p=s.match(/primes?\\s*[=:]\\s*(\\d+)/i); return !!m && !!p && Number(m[1])==={med} && Number(p[1])==={primes}",
)

# 10. markdown table -> csv ------------------------------------------------
md = """# Q4 vendors

| Vendor | City | Note | Amount |
|--------|------|------|-------:|
| Acme, Inc. | Cluj | paid "early" | 1200 |
| Beta SRL | Iasi | - | 80.5 |
| Gamma | Brasov, RO | net 30 | 15000 |

Some text after the table.
"""
want10 = 'Vendor,City,Note,Amount\n"Acme, Inc.",Cluj,"paid ""early""",1200\nBeta SRL,Iasi,-,80.5\nGamma,"Brasov, RO",net 30,15000\n'
task(
    "md-to-csv",
    "Turn the table in vendors.md into vendors.csv (RFC 4180: comma-separated, fields with commas or quotes are double-quoted, quotes doubled, header row kept, trimmed cells, newline after every row).",
    {"vendors.md": md},
    f"return fs.read('vendors.csv').replace(/\\r\\n/g,'\\n')==={json.dumps(want10)}",
)

# 11. dedupe contacts ------------------------------------------------------
people = [("Ana Pop", "ana.pop@example.com"), ("Radu Ion", "radu@example.ro"), ("Ioana M", "ioana.m@example.com"), ("Vlad T", "vlad@t.ro"), ("Elena S", "elena@s.com"), ("Dan C", "dan@c.org")]
crows, seen, want11 = ["name,email,phone"], set(), ["name,email,phone"]
for k in range(30):
    n, e = R.choice(people)
    variant = R.choice([e, e.upper(), " " + e + " ", e.capitalize()])
    digits = f"07{R.randint(10000000, 99999999)}"
    phone = R.choice([digits, f"+40 {digits[1:4]} {digits[4:7]} {digits[7:]}", f"{digits[:4]}-{digits[4:7]}-{digits[7:]}"])
    crows.append(f"{n},{variant},{phone}")
    key = e.lower()
    if key not in seen:
        seen.add(key)
        d = "".join(c for c in phone if c.isdigit())
        d = "0" + d[2:] if d.startswith("40") else d
        want11.append(f"{n},{key},{d}")
task(
    "dedupe",
    "contacts.csv has duplicate people: the same email with different case or stray spaces. Write clean.csv with the same header, one row per person (keep the FIRST occurrence, in original order), email lowercased and trimmed, phone reduced to the 10-digit Romanian national form (e.g. 0721234567: digits only, a +40 prefix becomes 0).",
    {"contacts.csv": "\n".join(crows) + "\n"},
    f"var got=fs.read('clean.csv').replace(/\\r\\n/g,'\\n').trim().split('\\n'); return JSON.stringify(got)==={json.dumps(json.dumps(want11, separators=(",", ":")))}",
)

# 12. maze -----------------------------------------------------------------
W, H = 41, 21
g = [["#"] * W for _ in range(H)]


def carve(x, y):
    g[y][x] = "."
    d = [(2, 0), (-2, 0), (0, 2), (0, -2)]
    R.shuffle(d)
    for dx, dy in d:
        nx, ny = x + dx, y + dy
        if 0 < nx < W - 1 and 0 < ny < H - 1 and g[ny][nx] == "#":
            g[y + dy // 2][x + dx // 2] = "."
            carve(nx, ny)


import sys
sys.setrecursionlimit(10000)
carve(1, 1)
for _ in range(25):  # open some loops so it isn't a tree
    x, y = R.randrange(1, W - 1), R.randrange(1, H - 1)
    g[y][x] = "."
g[1][1], g[H - 2][W - 2] = "S", "E"
from collections import deque
q, dist = deque([(1, 1)]), {(1, 1): 0}
while q:
    x, y = q.popleft()
    for dx, dy in [(1, 0), (-1, 0), (0, 1), (0, -1)]:
        nx, ny = x + dx, y + dy
        if g[ny][nx] != "#" and (nx, ny) not in dist:
            dist[(nx, ny)] = dist[(x, y)] + 1
            q.append((nx, ny))
steps12 = dist[(W - 2, H - 2)]
task(
    "maze",
    "maze.txt is a grid: # wall, . open, S start, E end. Moving up/down/left/right one cell per step, what is the fewest steps from S to E? Answer with just the number.",
    {"maze.txt": "\n".join("".join(r) for r in g) + "\n"},
    NUMS + f"return nums(answer).indexOf({steps12})>=0",
)

os.makedirs(OUT, exist_ok=True)
for f in os.listdir(OUT):
    if f.endswith(".json"):
        os.remove(os.path.join(OUT, f))
for name, t in tasks.items():
    with open(os.path.join(OUT, name + ".json"), "w") as fh:
        json.dump(t, fh, indent=2, ensure_ascii=False)
        fh.write("\n")
print(f"{len(tasks)} tasks -> {OUT}")

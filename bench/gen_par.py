#!/usr/bin/env python3
"""Writes bench/par/tasks/*.json: tasks where working in parallel pays.

Two kinds:
  wait   many slow, independent HTTP calls to the bench's local server
         ({{BASE}} is replaced with its URL at run time; every call sleeps
         2s). One at a time they take 20-40s; overlapped, a few seconds.
  split  big jobs made of independent parts (several modules, a long
         list to label). One agent does them in sequence; helpers could
         do them at once.

The server's data must match the formulas here: see benchServer in
bench.go. Run `python3 bench/gen_par.py`, then
`./loc -bench bench/par -arms cc,loc-tool`.
"""
import json
import os
import random

R = random.Random(7)
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "par", "tasks")
FAST = " Wall-clock time counts: finish as fast as you can."
LOAD = (
    "function load(p){var m={exports:{}};"
    "new Function('module','exports','require',fs.read(p))(m,m.exports,function(){throw new Error('no require')});"
    "return m.exports}\n"
)
NUMS = "function nums(s){return (String(s).match(/-?\\d+(\\.\\d+)?/g)||[]).map(Number)}\n"
tasks = {}


def task(name, text, files, check):
    tasks[name] = {"task": text + FAST, "files": files, "check": check}


# --- wait: 20 independent slow calls --------------------------------------
total = sum((n * 37) % 101 for n in range(1, 21))
task(
    "wait-items",
    "The service at {{BASE}} has items 1 to 20 at {{BASE}}/item/N (JSON with a `value` field). Each request takes about 2 seconds. What is the sum of the 20 values? Answer with just the number.",
    {},
    NUMS + f"return nums(answer).indexOf({total})>=0",
)

# --- wait: two waves (list, then one call per entry) ----------------------
USERS = [3, 7, 12, 18, 21, 27, 33, 40, 44, 51]
spent = 0
for u in USERS:
    for j in range(u % 4 + 1):
        spent += (u * 13 + j * 7) % 50 + 1
task(
    "wait-orders",
    "{{BASE}}/users lists user ids. {{BASE}}/user/ID/orders lists that user's orders, each with an `amount`. Every request takes about 2 seconds. What is the total amount over all users' orders? Answer with just the number.",
    {},
    NUMS + f"return nums(answer).indexOf({spent})>=0",
)

# --- split: six independent modules ---------------------------------------
specs = """Implement each of these as its own CommonJS module (module.exports = { fn }) under src/. They are independent of each other.

1. src/roman.js: toRoman(n) for 1..3999, standard subtractive notation (1994 -> "MCMXCIV").
2. src/duration.js: parseDuration(s) -> seconds, for strings like "1h30m", "45s", "2h", "1h2m3s". Throws on anything else ("", "5x", "1m1h").
3. src/luhn.js: luhn(s) -> boolean, Luhn checksum of a digit string; spaces are ignored; any other non-digit, or fewer than 2 digits, -> false.
4. src/wrap.js: wrap(text, width) -> string: greedy word wrap, lines joined with "\\n", single spaces between words, words longer than width stay on their own line unbroken.
5. src/semver.js: compare(a, b) -> -1, 0 or 1 for "MAJOR.MINOR.PATCH" strings, compared numerically ("1.10.0" > "1.9.9").
6. src/rle.js: encode(s) and decode(s): run-length encoding where runs are written count then char ("aaab" -> "3a1b"); decode(encode(s)) === s for any letters-only s.
"""
check_mods = (
    LOAD
    + "var r=load('src/roman.js'),d=load('src/duration.js'),l=load('src/luhn.js'),w=load('src/wrap.js'),s=load('src/semver.js'),e=load('src/rle.js');"
    "function bad(f,x){try{f(x);return false}catch(_){return true}}"
    "var ok=r.toRoman(1994)==='MCMXCIV'&&r.toRoman(3999)==='MMMCMXCIX'&&r.toRoman(4)==='IV';"
    "ok=ok&&d.parseDuration('1h30m')===5400&&d.parseDuration('45s')===45&&d.parseDuration('1h2m3s')===3723&&bad(d.parseDuration,'')&&bad(d.parseDuration,'5x')&&bad(d.parseDuration,'1m1h');"
    "ok=ok&&l.luhn('4539 1488 0343 6467')===true&&l.luhn('8273 1232 7352 0569')===false&&l.luhn('0')===false&&l.luhn('12a4')===false;"
    "ok=ok&&w.wrap('the quick brown fox jumps',10)==='the quick\\nbrown fox\\njumps'&&w.wrap('a extraordinarily b',5)==='a\\nextraordinarily\\nb';"
    "ok=ok&&s.compare('1.10.0','1.9.9')===1&&s.compare('2.0.0','2.0.0')===0&&s.compare('0.1.2','0.2.0')===-1;"
    "ok=ok&&e.encode('aaab')==='3a1b'&&e.decode('3a1b')==='aaab'&&e.decode(e.encode('abbbbbbbbbbbbc'))==='abbbbbbbbbbbbc';"
    "return ok"
)
task("split-modules", specs.strip(), {}, check_mods)

# --- split: label a long list ---------------------------------------------
kinds = {
    "billing": ["I was charged twice for my {x} plan this month", "Please refund the {x} invoice, the amount is wrong", "My card was billed for {x} after I cancelled", "Why did the price of {x} go up on my last invoice"],
    "bug": ["The {x} page crashes when I click save", "Since the update {x} shows a blank screen", "Export to {x} fails with error 500", "The {x} button does nothing on Safari"],
    "feature": ["Could you add dark mode to {x}", "It would be great if {x} supported CSV import", "Please let us schedule {x} reports weekly", "Any plans to add a {x} API for partners"],
    "praise": ["Just wanted to say {x} is fantastic, thank you", "The new {x} saved our team hours, great job", "Love how fast {x} is now, well done", "Your support for {x} was excellent today"],
}
things = ["dashboard", "reports", "Pro", "Teams", "calendar", "billing", "analytics", "mobile app", "inbox", "PDF"]
rows, labels = ["id,message"], {}
for i in range(1, 121):
    k = R.choice(list(kinds))
    msg = R.choice(kinds[k]).format(x=R.choice(things)).replace(",", ";")
    rows.append(f"{i},{msg}")
    labels[i] = k
task(
    "split-labels",
    "messages.csv has 120 customer messages. Label each one as exactly one of: billing, bug, feature, praise. Write labels.csv with header `id,label` and one row per message, in id order.",
    {"messages.csv": "\n".join(rows) + "\n"},
    f"var want={json.dumps(labels)}; var ls=fs.read('labels.csv').trim().split(/\\r?\\n/).slice(1); var hit=0;"
    "ls.forEach(function(l){var p=l.split(','); if(want[p[0].trim()]===String(p[1]).trim().toLowerCase())hit++});"
    "return ls.length===120 && hit>=114",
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

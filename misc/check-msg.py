#!/usr/bin/env python3
"""checkmsg.py — the commit-message gate.

Every rule below is from docs/development-principles.md, "What a commit message
looks like". They are checked here because none of them is enforced by anything
else, and because I have broken the wrap rule four times by writing prose by hand.

Usage:  git log -1 --format=%B | python3 checkmsg.py     (exit 1 = do not commit)
        python3 checkmsg.py < file
"""
import re
import subprocess
import sys

WIDTH = 85
TITLE_MIN, TITLE_MAX = 90, 125
# The document lists the types in use and says a new one needs a precedent first.
# Precedent is a fact about history, so history is what decides it here rather than
# a list that goes stale the day someone writes a commit of a kind not yet listed.
DOCUMENTED = {"fix", "refactor", "docs", "feat", "test", "chore", "perf", "remove"}


def attested_types():
    out = subprocess.run(["git", "log", "--format=%s", "-300"],
                         capture_output=True, text=True).stdout
    return {m.group(1) for m in re.finditer(r"^([a-z]+)[(:,]", out, re.M)}

FIX = "--fix" in sys.argv


def greedy(words):
    """Pack words into lines no longer than WIDTH. A word never splits."""
    out, cur = [], ""
    for w in words:
        if not cur:
            cur = w
        elif len(cur) + 1 + len(w) <= WIDTH:
            cur += " " + w
        else:
            out.append(cur)
            cur = w
    if cur:
        out.append(cur)
    return out


def rewrap(text):
    """Fill every paragraph to WIDTH. Lines are joined into words first — passing
    the lines themselves to greedy packs one line per output line, which is what
    makes a rewrap look like it worked while changing nothing."""
    out, para = [], []
    for line in text.split("\n"):
        if not line.strip():
            if para:
                out.extend(greedy(" ".join(para).split()))
                para = []
            out.append("")
            continue
        para.append(line.strip())
    if para:
        out.extend(greedy(" ".join(para).split()))
    while out and not out[-1]:
        out.pop()
    return "\n".join(out)


raw = sys.stdin.read()
if FIX:
    if "\n\n" in raw:
        t, _, b = raw.partition("\n\n")
        sys.stdout.write(t + "\n\n" + rewrap(b) + ("\n" if b.endswith("\n") else ""))
    else:
        sys.stdout.write(raw)
    sys.exit(0)

if "\n\n" not in raw.strip():
    print("FAIL: the title and the body need a blank line between them")
    sys.exit(1)

title, _, body = raw.partition("\n\n")
lines = body.split("\n")
nonblank = [l for l in lines if l.strip()]
problems = []


def wrapped_early(ls):
    """Lines that could have taken one more word without passing WIDTH — that is,
    lines wrapped early."""
    out = []
    for i, l in enumerate(ls):
        if not l.strip() or i + 1 >= len(ls) or not ls[i + 1].strip():
            continue
        if len(l) + 1 + len(ls[i + 1].split(" ")[0]) <= WIDTH:
            out.append((i + 1, len(l), ls[i + 1].split(" ")[0]))
    return out


# The title
if not (TITLE_MIN <= len(title) <= TITLE_MAX):
    problems.append(f"title is {len(title)} chars, want {TITLE_MIN}-{TITLE_MAX}")

m = re.match(r"^([a-z]+)", title)
if not m:
    problems.append(f"the title does not start with a type — {title[:60]}")
else:
    known = DOCUMENTED | attested_types()
    if m.group(1) not in known:
        problems.append(
            f"type '{m.group(1)}' is neither listed in the document nor attested in history")

if ": " not in title:
    problems.append("the title has no ': ' separating it from its summary")

# The body
over = [l for l in lines if len(l) > WIDTH]
if over:
    problems.append(f"{len(over)} body lines are longer than {WIDTH} chars")

early = wrapped_early(lines)
if early:
    ln, L, w = early[0]
    problems.append(
        f"{len(early)} lines wrapped early: line {ln} is {L} chars and could still "
        f"have taken '{w}' (limit {WIDTH})")

if "Verified:" not in body:
    problems.append("there is no Verified: block")
else:
    if "Claims:" in body and body.index("Claims:") < body.index("Verified:"):
        problems.append("Claims: must come after Verified:")

if problems:
    print("does not qualify:")
    for p in problems:
        print("  - " + p)
    sys.exit(1)

print(f"qualifies: title {len(title)}, longest body line {max(len(l) for l in nonblank)}, 0 wrapped early")
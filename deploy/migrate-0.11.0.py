#!/usr/bin/env python3
"""Migrate a gha-scaleset config to 0.11.0 (rfc GHA-011), in place.

Moves the per-runner limits under runner.resources.max (root and every
aux profile), keeping comments and layout of everything else:

    runner.cpus        -> runner.resources.max.cpus
    runner.memoryMB    -> runner.resources.max.memoryMB
    runner.pidsLimit   -> runner.resources.max.pids
    runner.diskMB      -> runner.resources.max.diskMB
    runner.ioReadMBps  -> runner.resources.max.ioReadMBps
    runner.ioWriteMBps -> runner.resources.max.ioWriteMBps
    runner.ioWeight    -> dropped (io.weight now follows runner.resources.min.cpus);
                          reported so you can set a min instead

Usage: migrate-0.11.0.py <config.yaml> [...]   (writes <file>.bak-pre-0.11.0)
       migrate-0.11.0.py --check <config.yaml>  (exit 1 if a migration is needed)

Line-based on purpose (no YAML round trip, so comments survive): it handles
block-style `runner:` mappings, the only style the examples and the
installer write. Flow style (`runner: {cpus: 2}`) is reported, not touched.
"""
import re
import shutil
import sys

MOVE = {"cpus": "cpus", "memoryMB": "memoryMB", "pidsLimit": "pids", "diskMB": "diskMB",
        "ioReadMBps": "ioReadMBps", "ioWriteMBps": "ioWriteMBps"}
DROP = {"ioWeight"}
KEY = re.compile(r"^(\s*)([A-Za-z][A-Za-z0-9_-]*):(.*)$")


def migrate(lines):
    out, notes, i = [], [], 0
    while i < len(lines):
        line = lines[i]
        m = KEY.match(line)
        if not (m and m.group(2) == "runner"):
            out.append(line)
            i += 1
            continue
        ind, rest = len(m.group(1)), m.group(3)
        if rest.strip().startswith("{"):
            notes.append(f"line {i+1}: flow-style runner: mapping, migrate by hand")
            out.append(line)
            i += 1
            continue
        out.append(line)
        i += 1
        # the block: lines indented deeper than `runner:` (and blank/comment lines inside)
        block = []
        while i < len(lines):
            l = lines[i]
            if l.strip() == "" or l.lstrip().startswith("#"):
                block.append(l)
                i += 1
                continue
            if len(l) - len(l.lstrip()) <= ind:
                break
            block.append(l)
            i += 1
        # trailing blank/comment lines belong after the block
        tail = []
        while block and (block[-1].strip() == "" or block[-1].lstrip().startswith("#")):
            tail.insert(0, block.pop())
        child = None
        moved, kept, has_resources = [], [], False
        for l in block:
            km = KEY.match(l)
            depth = len(l) - len(l.lstrip())
            if child is None and km:
                child = depth
            if km and depth == child and km.group(2) in MOVE:
                val = km.group(3)
                moved.append((MOVE[km.group(2)], val))
                continue
            if km and depth == child and km.group(2) in DROP:
                notes.append(f"runner.{km.group(2)}:{km.group(3).split('#')[0].rstrip()} dropped: io.weight now follows runner.resources.min.cpus")
                continue
            if km and depth == child and km.group(2) == "resources":
                has_resources = True
            kept.append(l)
        if moved and has_resources:
            # both old keys and a resources: block: don't guess the merge
            notes.append(f"line {i}: runner has old keys and resources: already; merge them into resources.max by hand")
            out.extend(block)
            out.extend(tail)
            continue
        if moved:
            for k, _ in moved:
                old = next(o for o, n in MOVE.items() if n == k)
                notes.append(f"runner.{old} -> runner.resources.max.{k}")
            pad = " " * (child if child is not None else ind + 2)
            step = (child - ind) if child is not None else 2
            kept.append(f"{pad}resources:")
            kept.append(f"{pad}{' ' * step}max:")
            for k, v in moved:
                kept.append(f"{pad}{' ' * 2 * step}{k}:{v}")
        out.extend(kept)
        out.extend(tail)
    return out, notes


def main(argv):
    check = argv[:1] == ["--check"]
    files = argv[1:] if check else argv
    if not files:
        print(__doc__)
        return 2
    need = False
    for f in files:
        with open(f) as fh:
            lines = fh.read().split("\n")
        out, notes = migrate(lines)
        changed = out != lines
        need = need or changed
        for n in notes:
            print(f"{f}: {n}")
        if changed and not check:
            shutil.copy2(f, f + ".bak-pre-0.11.0")
            with open(f, "w") as fh:
                fh.write("\n".join(out))
            print(f"{f}: migrated (backup {f}.bak-pre-0.11.0)")
        elif not changed:
            print(f"{f}: nothing to migrate")
    return 1 if (check and need) else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

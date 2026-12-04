# Free-space gate, live (bbb-invoices, 2026-11-20, scratch only)

A 12 GiB btrfs image as the pool (sparse; on the host's 581 GB ext4),
the real `cloneVol` / `clonePool` / `clonevol.Space` code, run as the
dropped daemon user. Default levels for a 12 GiB pool (everything on top of
the 1 GiB slack): warn 3481 MiB, reserve 3481 MiB, resume 4710 MiB.

One clone wrote 512 MiB at a time:

| free (MiB) | below warn | short | gate | what happened |
|---|---|---|---|---|
| 11759 ... 3567 | no | no | open | |
| **3055** | yes | **yes** | **closed** | next clone refused (`free space below the reserve`); promotion skipped (`low_space`); one error log line |
| 3567, 4079, 4591 (files deleted) | no | yes | closed | hysteresis: still below resume |
| **5103** | no | no | **open** | one "has room again" line; the next clone works |

No staging mount or clone was left behind (the probe released every clone
through `cloneVol.Release`, which also unstages).

Found on the way:

1. **The reserve was counted from zero**, so on this 12 GiB pool only
   1.4 GiB sat between the reserve and the 1 GiB slack: less than one
   runner pulls before the next check. The levels are now counted on top
   of the slack (warn, reserve and resume all include it).
2. **A first probe never reached the reserve** because btrfs refused the
   writes with "Disk quota exceeded" first: the probe's clone had a
   per-runner limit. Working as designed (the quota protects the pool
   before the reserve does); the probe now writes without a limit.
3. **A staging mount leaked** when the first probe exited without releasing
   its second clone (cleaned up by hand). The daemon now releases clones of
   runners it doesn't know at start (`CleanupStaleSlots`), staging included.

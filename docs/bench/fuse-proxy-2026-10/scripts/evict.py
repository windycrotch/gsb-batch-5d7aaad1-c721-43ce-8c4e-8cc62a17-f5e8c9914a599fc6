#!/usr/bin/env python3
"""Drop the page cache of every file in the given directories (host side).

usage: sudo evict.py <dir>...   (uses POSIX_FADV_DONTNEED after a sync)
"""
import os
import sys

os.sync()
for d in sys.argv[1:]:
    for name in os.listdir(d):
        fd = os.open(os.path.join(d, name), os.O_RDONLY)
        try:
            os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
        finally:
            os.close(fd)

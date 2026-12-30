#!/usr/bin/python3
"""Preview or prune superseded Oak root filesystems on the local host."""

import argparse
from contextlib import closing
import os
from pathlib import Path
import re
import sqlite3
import stat
import time


# A rejected deployment may be newer than the active release. Never use
# the latest attempt as the anchor for keeping a rollback copy.
CANDIDATES = """
SELECT r.id, r.app, r.rootfs, active.rootfs, previous.rootfs
FROM apps a
JOIN releases active ON active.id = a.active_release_id AND active.app = a.name
JOIN releases previous ON previous.id = (
    SELECT max(id) FROM releases WHERE app = a.name AND id < active.id
)
JOIN releases r ON r.app = a.name AND r.id < previous.id
WHERE a.node_id = 'local' AND r.node_id = 'local'
  AND datetime(r.created_at) < datetime(?, 'unixepoch')
  AND NOT EXISTS (SELECT 1 FROM machines WHERE release_id = r.id)
  AND NOT EXISTS (SELECT 1 FROM apps WHERE active_release_id = r.id)
  AND NOT EXISTS (SELECT 1 FROM releases WHERE rootfs = r.rootfs AND id != r.id)
  AND NOT EXISTS (SELECT 1 FROM volumes WHERE path = r.rootfs)
ORDER BY r.app, r.id
"""


def open_images():
    # Include untracked VMs and external readers. Fail closed on access errors.
    paths = set()
    for process in Path("/proc").iterdir():
        if process.name.isdigit():
            try:
                for fd in (process / "fd").iterdir():
                    try:
                        target = os.readlink(fd)
                    except FileNotFoundError:
                        continue
                    if target.endswith(".ext4"):
                        paths.add(target)
            except (FileNotFoundError, ProcessLookupError):
                continue
    return paths


def prune(data, apply):
    cutoff = time.time() - 7 * 86400
    database = (data / "oak.db").as_uri() + ("?mode=rw" if apply else "?mode=ro")
    plan = []
    with closing(sqlite3.connect(database, uri=True)) as db, db:
        db.execute("PRAGMA foreign_keys = ON")
        db.execute("BEGIN IMMEDIATE" if apply else "BEGIN")
        busy = open_images()
        for rid, app, path, active, previous in db.execute(CANDIDATES, (cutoff,)):
            if path in busy or not (Path(active).is_file() and Path(previous).is_file()):
                continue
            image = Path(path)
            if (not re.fullmatch(r"[a-z0-9][a-z0-9-]*", app)
                    or not re.fullmatch(r"[0-9]+[.]ext4", image.name)
                    or image.parent != data / "images" / app
                    or image.resolve(strict=True) != image):
                raise ValueError(f"Unexpected rootfs for release {rid}")
            info = image.lstat()
            if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_mtime >= cutoff:
                continue
            plan.append((rid, image, info))

        if apply:
            db.executemany("DELETE FROM releases WHERE id = ?", [(rid,) for rid, _, _ in plan])

    # Only unlink after commit. A failed transaction must leave every image intact.
    for rid, image, info in plan:
        print(f"{'prune' if apply else 'would prune'} release={rid} image={image}", flush=True)
        if apply:
            if not os.path.samestat(info, image.lstat()):
                raise RuntimeError(f"Replaced image for release {rid}")
            image.unlink()
    size = sum(info.st_blocks * 512 for _, _, info in plan)
    print(f"apply={apply} images={len(plan)} allocated_bytes={size} GiB={size / 2**30:.2f}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--apply", action="store_true", help="delete the listed releases and images")
    args = parser.parse_args()
    if os.geteuid() != 0:
        parser.error("run as root to check open VM disks")
    prune(Path("/var/lib/oak"), args.apply)

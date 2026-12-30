import os
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import patch

import retention


class RetentionTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.db = sqlite3.connect(self.root / "oak.db")
        self.addCleanup(self.db.close)
        schema = Path(__file__).resolve().parents[1] / "internal/store/schema.sql"
        self.db.executescript(schema.read_text())
        self.db.execute("INSERT INTO apps(name,config) VALUES('test','{}')")
        (self.root / "images/test").mkdir(parents=True)
        for rid in range(1, 11):
            path = self.image(rid)
            path.touch()
            os.utime(path, (1, 1))
            self.db.execute("""
                INSERT INTO releases(id,app,image,rootfs,cmd,env,created_at)
                VALUES(?, 'test','image',?,'[]','[]','2020-01-01')
            """, (rid, str(path)))
        self.db.execute("UPDATE apps SET active_release_id=9")
        self.db.commit()
        scan = patch.object(retention, "open_images", return_value={str(self.image(3))})
        scan.start()
        self.addCleanup(scan.stop)

    def image(self, rid):
        return self.root / f"images/test/{rid}.ext4"

    def assert_remaining(self, expected):
        ids = {rid for rid, in self.db.execute("SELECT id FROM releases")}
        self.assertEqual(ids, set(expected))
        self.assertEqual({int(p.stem) for p in self.root.glob("images/test/*.ext4")}, ids)

    def test_protect_live_previous_failed_new_recent_busy_and_volume(self):
        self.db.execute("""
            INSERT INTO machines(id,app,release_id,ip,tap,state)
            VALUES('vm','test',2,'ip','tap','starting')
        """)
        self.db.execute("UPDATE releases SET created_at=datetime('now') WHERE id=4")
        self.image(5).touch()
        self.db.execute("INSERT INTO volumes(name,app,path,size_gb) VALUES('v','test',?,1)",
                        (str(self.image(6)),))
        self.db.commit()
        retention.prune(self.root, False)
        self.assert_remaining(range(1, 11))
        retention.prune(self.root, True)
        self.assert_remaining([2, 3, 4, 5, 6, 8, 9, 10])
        retention.prune(self.root, True)
        self.assert_remaining([2, 3, 4, 5, 6, 8, 9, 10])

    def test_missing_active_or_rollback_disk(self):
        self.db.execute("UPDATE apps SET active_release_id=NULL")
        self.db.commit()
        retention.prune(self.root, True)
        self.assert_remaining(range(1, 11))
        self.db.execute("UPDATE apps SET active_release_id=9")
        self.db.commit()
        self.image(8).rename(self.root / "missing")
        retention.prune(self.root, True)
        self.assertTrue(self.image(1).exists())

    def test_symlink_aborts_whole_plan(self):
        outside = self.root / "volume.img"
        outside.touch()
        self.image(7).unlink()
        self.image(7).symlink_to(outside)
        with self.assertRaises(ValueError):
            retention.prune(self.root, True)
        self.assertTrue(outside.exists())
        self.assert_remaining(range(1, 11))

    def test_database_failure_does_not_remove_disks(self):
        self.db.execute("""CREATE TRIGGER stop BEFORE DELETE ON releases WHEN OLD.id=7
                           BEGIN SELECT RAISE(ABORT, 'stop'); END""")
        with self.assertRaises(sqlite3.IntegrityError):
            retention.prune(self.root, True)
        self.assert_remaining(range(1, 11))

// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Feryx-Official/dvpnd/v9/types"
)

func closeDB(t *testing.T, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestDatabaseFileIsPrivate: the session database holds wallet addresses
// and proxy UUIDs, so its file is readable by its owner only, a file an
// earlier release left readable by others included. Only the 0700 home
// directory protected it before.
//
// Rules: [PV-6].
func TestDatabaseFileIsPrivate(t *testing.T) {
	for name, existing := range map[string]bool{"new": false, "left readable by others": true} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data.db")
			if existing {
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			db, err := OpenDatabase(path)
			if err != nil {
				t.Fatal(err)
			}
			db.Create(&types.Session{ID: 1, Key: "k", Address: "a"})
			closeDB(t, db)

			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("mode %o, want 600", info.Mode().Perm())
			}
		})
	}
}

// TestDatabaseSettings: the settings the node depends on are set where it
// opens the file, not left to the driver's defaults: secure_delete (PV-4),
// a rollback journal deleted after each write (a write-ahead log would keep
// a deleted row's content until a checkpoint), and five seconds' wait for a
// lock held by another of the pool's connections, rather than failing at
// once.
//
// Rules: [PV-4].
func TestDatabaseSettings(t *testing.T) {
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeDB(t, db) })

	for pragma, want := range map[string]string{"secure_delete": "1", "journal_mode": "delete", "busy_timeout": "5000"} {
		var got string
		if err := db.Raw("PRAGMA " + pragma).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("PRAGMA %s = %s, want %s", pragma, got, want)
		}
	}
}

// TestADeletedSessionIsGone: a session row deleted the plain way is gone
// from the file, its wallet address, peer key and kept configuration with
// it, and its id can be used again. With gorm's soft delete a plain delete only stamped
// deleted_at, and every delete had to remember Unscoped.
//
// Rules: [PV-4].
func TestADeletedSessionIsGone(t *testing.T) {
	const address, key, kept = "feryx1softdeletemarker", "softdeletepeerkey", "keptclientkeymarker"

	path := filepath.Join(t.TempDir(), "data.db")
	db, err := OpenDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&types.Session{ID: 1, Key: key, Address: address, Result: []byte(kept)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&types.Session{}, 1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&types.Session{ID: 1, Key: "other", Address: "other"}).Error; err != nil {
		t.Errorf("the id of a deleted session cannot be used again: %v", err)
	}
	closeDB(t, db)

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(address)) || bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte(kept)) {
		t.Errorf("the deleted session is still in the file")
	}
}

// earlierSession is the session row as the release before the kept answers
// wrote it.
type earlierSession struct {
	ID           uint64 `gorm:"primaryKey;uniqueIndex:idx_sessions_id"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Subscription uint64 `gorm:"index:idx_sessions_subscription_address"`
	Key          string `gorm:"uniqueIndex:idx_sessions_key"`
	Address      string `gorm:"index:idx_sessions_address;index:idx_sessions_subscription_address"`
	Available    int64
	Download     int64
	Upload       int64
	BaseDownload int64
	BaseUpload   int64
	BaseDuration int64
	MaxDuration  int64
}

func (earlierSession) TableName() string { return "sessions" }

// TestAnEarlierSessionTableGainsTheKeptAnswer: the session table an earlier
// release wrote gains the columns a kept answer needs when the node opens
// it: its rows read with nothing kept, and a row of this release keeps its
// request, its result and what its earlier peers served.
//
// Rules: [SL-23].
func TestAnEarlierSessionTableGainsTheKeptAnswer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	earlier, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := earlier.AutoMigrate(&earlierSession{}); err != nil {
		t.Fatal(err)
	}
	if err := earlier.Create(&earlierSession{ID: 1, Key: "k1", Address: "a", Download: 9}).Error; err != nil {
		t.Fatal(err)
	}
	closeDB(t, earlier)

	db, err := OpenDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeDB(t, db) })

	var row types.Session
	if err := db.Where(&types.Session{ID: 1}).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Download != 9 || row.RequestSum != nil || row.Result != nil || row.ServedBefore != 0 {
		t.Fatalf("the earlier row reads %+v", row)
	}
	mine := types.Session{ID: 2, Key: "k2", Address: "a", RequestSum: []byte{1, 2}, Result: []byte("assignment"), ServedBefore: 7}
	if err := db.Create(&mine).Error; err != nil {
		t.Fatal(err)
	}
	var back types.Session
	if err := db.Where(&types.Session{ID: 2}).First(&back).Error; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back.RequestSum, mine.RequestSum) || string(back.Result) != "assignment" || back.ServedBefore != 7 {
		t.Fatalf("this release's row reads %+v", back)
	}
}

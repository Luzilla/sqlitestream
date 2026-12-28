package sqlitestream_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/benbjohnson/litestream/file" // registers the file:// scheme for tests
	"github.com/luzilla/sqlitestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSuite(t *testing.T) {
	// Open with no replica URL opens a usable WAL-mode database.
	t.Run("OpenNoReplica", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")

		db, err := sqlitestream.Open(t.Context(), path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close(t.Context()) })

		require.NotNil(t, db.DB())

		_, err = db.DB().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`)
		require.NoError(t, err)
		_, err = db.DB().Exec(`INSERT INTO t (v) VALUES (?)`, "hello")
		require.NoError(t, err)

		var v string
		require.NoError(t, db.DB().QueryRow(`SELECT v FROM t WHERE id = 1`).Scan(&v))
		assert.Equal(t, "hello", v)

		var mode string
		require.NoError(t, db.DB().QueryRow(`PRAGMA journal_mode`).Scan(&mode))
		assert.Equal(t, "wal", mode)
	})

	// Open fails right away when the file cannot be opened.
	t.Run("OpenBadPath", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing-dir", "test.db")

		_, err := sqlitestream.Open(t.Context(), path)
		require.Error(t, err)
	})

	// Close is safe on a nil receiver.
	t.Run("CloseNil", func(t *testing.T) {
		var db *sqlitestream.DB
		assert.NoError(t, db.Close(t.Context()))
	})

	// Sync status accessors are safe on a nil receiver and without a replica.
	t.Run("SyncStatusNoReplica", func(t *testing.T) {
		var nilDB *sqlitestream.DB
		assert.False(t, nilDB.Replicating())
		assert.False(t, nilDB.Retention())
		assert.True(t, nilDB.LastSyncedAt().IsZero())
		_, err := nilDB.SyncStatus(t.Context())
		assert.ErrorIs(t, err, sqlitestream.ErrNotReplicating)

		db, err := sqlitestream.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close(t.Context()) })

		assert.False(t, db.Replicating())
		assert.False(t, db.Retention())
		assert.True(t, db.LastSyncedAt().IsZero())
		_, err = db.SyncStatus(t.Context())
		assert.ErrorIs(t, err, sqlitestream.ErrNotReplicating)
	})

	// With a replica configured, LastSyncedAt reflects the background sync.
	t.Run("SyncStatusWithReplica", func(t *testing.T) {
		replicaURL := "file://" + filepath.Join(t.TempDir(), "replica")
		db, err := sqlitestream.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"),
			sqlitestream.WithReplicaURL(replicaURL))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close(t.Context()) })

		assert.True(t, db.Replicating())
		assert.True(t, db.Retention()) // litestream default

		_, err = db.DB().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			return !db.LastSyncedAt().IsZero()
		}, 10*time.Second, 100*time.Millisecond, "no sync recorded")
		assert.WithinDuration(t, time.Now(), db.LastSyncedAt(), time.Minute)

		_, err = db.SyncStatus(t.Context())
		assert.NoError(t, err)
	})

	// WithLogger also receives litestream's own logs (here: the upload).
	t.Run("WithLogger", func(t *testing.T) {
		var out bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))

		replicaURL := "file://" + filepath.Join(t.TempDir(), "replica")
		db, err := sqlitestream.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"),
			sqlitestream.WithReplicaURL(replicaURL),
			sqlitestream.WithLogger(logger))
		require.NoError(t, err)

		_, err = db.DB().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`)
		require.NoError(t, err)
		require.NoError(t, db.Close(t.Context())) // flushes, stops all logging

		assert.Contains(t, out.String(), "ltx file uploaded")
	})

	// A final flush that fails is returned by Close, not only logged.
	t.Run("CloseReturnsFailedFlush", func(t *testing.T) {
		replicaURL := "file://" + filepath.Join(t.TempDir(), "replica")
		db, err := sqlitestream.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"),
			sqlitestream.WithReplicaURL(replicaURL))
		require.NoError(t, err)

		_, err = db.DB().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err = db.Close(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "final flush")
	})

	// Every write that succeeded before Close is in the replica.
	t.Run("CloseReplicatesAllWrites", func(t *testing.T) {
		replica := sqlitestream.WithReplicaURL("file://" + filepath.Join(t.TempDir(), "replica"))
		db, err := sqlitestream.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"), replica)
		require.NoError(t, err)
		_, err = db.DB().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY)`)
		require.NoError(t, err)

		// Insert until Close makes the handle unusable.
		written := make(chan int)
		go func() {
			n := 0
			for {
				if _, err := db.DB().Exec(`INSERT INTO t DEFAULT VALUES`); err != nil {
					written <- n
					return
				}
				n++
			}
		}()
		time.Sleep(200 * time.Millisecond)
		require.NoError(t, db.Close(t.Context()))
		want := <-written

		restorePath := filepath.Join(t.TempDir(), "restored.db")
		require.NoError(t, sqlitestream.Restore(t.Context(), restorePath, false, replica))
		restored, err := sqlitestream.Open(t.Context(), restorePath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = restored.Close(t.Context()) })

		var got int
		require.NoError(t, restored.DB().QueryRow(`SELECT count(*) FROM t`).Scan(&got))
		assert.Equal(t, want, got)
	})

	t.Run("restore", func(t *testing.T) {
		t.Run("RequiresReplicaURL", func(t *testing.T) {
			err := sqlitestream.Restore(t.Context(), filepath.Join(t.TempDir(), "out.db"), false)
			require.ErrorIs(t, err, sqlitestream.ErrNotReplicating)
			assert.Contains(t, err.Error(), "WithReplicaURL")
		})

		// Restore refuses to overwrite an existing file unless force is set. This is
		// checked before any replica access, so a dummy URL is fine.
		t.Run("RefusesExistingWithoutForce", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out.db")
			require.NoError(t, os.WriteFile(path, []byte("existing"), 0o600))

			err := sqlitestream.Restore(t.Context(), path, false,
				sqlitestream.WithReplicaURL("file:///nonexistent"))
			require.ErrorIs(t, err, sqlitestream.ErrExists)
		})

		// A failed forced restore keeps the existing file.
		t.Run("ForceKeepsFileOnFailure", func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "out.db")
			require.NoError(t, os.WriteFile(path, []byte("existing"), 0o600))

			err := sqlitestream.Restore(t.Context(), path, true,
				sqlitestream.WithReplicaURL("file://"+t.TempDir()))
			require.ErrorIs(t, err, sqlitestream.ErrReplicaEmpty)

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "existing", string(got))
			assert.Equal(t, []string{"out.db"}, fileNames(t, dir))
		})

		// A forced restore replaces the file and clears stale WAL/SHM and
		// litestream state.
		t.Run("ForceReplaces", func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "out.db")
			replica := sqlitestream.WithReplicaURL("file://" + filepath.Join(t.TempDir(), "replica"))

			db, err := sqlitestream.Open(t.Context(), path, replica)
			require.NoError(t, err)
			_, err = db.DB().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`)
			require.NoError(t, err)
			_, err = db.DB().Exec(`INSERT INTO t (v) VALUES (?)`, "survives")
			require.NoError(t, err)
			require.NoError(t, db.Close(t.Context()))

			for _, suffix := range []string{"", "-wal", "-shm"} {
				require.NoError(t, os.WriteFile(path+suffix, []byte("broken"), 0o600))
			}

			require.NoError(t, sqlitestream.Restore(t.Context(), path, true, replica))
			assert.Equal(t, []string{"out.db"}, fileNames(t, dir))

			restored, err := sqlitestream.Open(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = restored.Close(t.Context()) })

			var v string
			require.NoError(t, restored.DB().QueryRow(`SELECT v FROM t WHERE id = 1`).Scan(&v))
			assert.Equal(t, "survives", v)
		})

		t.Run("EmptyReplica", func(t *testing.T) {
			err := sqlitestream.Restore(t.Context(), filepath.Join(t.TempDir(), "out.db"), false,
				sqlitestream.WithReplicaURL("file://"+t.TempDir()))
			require.ErrorIs(t, err, sqlitestream.ErrReplicaEmpty)
		})
	})
}

// fileNames lists the entries in dir.
func fileNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

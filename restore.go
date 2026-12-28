package sqlitestream

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/benbjohnson/litestream"
)

// Restore is a one-shot restore from the replica (configured via
// WithReplicaURL) into outputPath. It refuses to overwrite an existing file
// unless force is true. The replica is first restored into a temporary file
// next to outputPath, so a failed restore leaves an existing database
// untouched. Used by ops scripts and the `firehose restore` subcommand.
func Restore(ctx context.Context, outputPath string, force bool, opts ...Option) error {
	cfg := apply(opts)
	if cfg.replicaURL == "" {
		return fmt.Errorf("%w: WithReplicaURL is required for restore", ErrNotReplicating)
	}

	switch _, err := os.Stat(outputPath); {
	case err == nil:
		if !force {
			return fmt.Errorf("%w: %s (pass force=true to overwrite)", ErrExists, outputPath)
		}
	case errors.Is(err, os.ErrNotExist):
		// ok — nothing to replace
	default:
		return fmt.Errorf("unexpected error opening path: %s (%w)", outputPath, err)
	}

	db, err := newLitestreamDB(outputPath, cfg)
	if err != nil {
		return err
	}

	tmpPath := outputPath + ".restore"
	if err := os.Remove(tmpPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear leftover restore file: %w", err)
	}
	defer os.Remove(tmpPath) // no-op after a successful rename

	opt := litestream.NewRestoreOptions()
	opt.OutputPath = tmpPath
	if err := db.Replica.Restore(ctx, opt); err != nil {
		// litestream reports an empty replica as either error, depending
		// on the client.
		if errors.Is(err, litestream.ErrNoSnapshots) || errors.Is(err, litestream.ErrTxNotAvailable) {
			return ErrReplicaEmpty
		}
		return fmt.Errorf("restore: %w", err)
	}

	if err := replaceDB(tmpPath, outputPath, db.MetaPath()); err != nil {
		return fmt.Errorf("replace destination: %w", err)
	}
	cfg.logger.Info("restored", "path", outputPath, "replica", cfg.replicaURL)
	return nil
}

// replaceDB moves the restored file at tmpPath to path. The old WAL, SHM
// and litestream state belong to the database being replaced, so they are
// removed first to give SQLite and litestream a clean slate.
func replaceDB(tmpPath, path, metaPath string) error {
	for _, stale := range []string{path + "-wal", path + "-shm"} {
		if err := os.Remove(stale); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.RemoveAll(metaPath); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

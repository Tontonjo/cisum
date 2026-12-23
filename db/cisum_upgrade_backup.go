// Cisum v0.12.0 - Automatic copy of the database before a schema upgrade.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
)

// upgradeBackupPrefix differs from backupPrefix, so scheduled backups never prune these copies.
const upgradeBackupPrefix = "cisum_before_upgrade"

// backupBeforeUpgrade copies the database to the backup folder. Older versions cannot open an upgraded
// database, so this copy is the only way back to them.
func backupBeforeUpgrade(ctx context.Context, db *sql.DB) (string, error) {
	if strings.Contains(Path, ":memory:") || strings.Contains(Path, "mode=memory") {
		return "", nil
	}
	path := filepath.Join(conf.Server().Backup.Path.MustPath(),
		fmt.Sprintf("%s_%s.db", upgradeBackupPrefix, time.Now().Format(backupSuffixLayout)))
	dest, err := sql.Open(Driver, path)
	if err != nil {
		return "", fmt.Errorf("creating '%s': %w", path, err)
	}
	defer dest.Close()
	start := time.Now()
	if err := copyDatabase(ctx, dest, db, nil); err != nil {
		_ = os.Remove(path) // a partial copy is useless
		return "", fmt.Errorf("copying the database to '%s': %w", path, err)
	}
	log.Info(ctx, "Database copied before the upgrade", "path", path, "elapsed", time.Since(start))
	return path, nil
}

// Cisum v0.12.0 - Tests of the database copy made before a schema upgrade.
package db

import (
	"database/sql"
	"os"
	"path/filepath"

	"github.com/navidrome/navidrome/conf"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("backupBeforeUpgrade", func() {
	var source *sql.DB
	var folder string

	BeforeEach(func() {
		folder = GinkgoT().TempDir()
		DeferCleanup(conf.SnapshotConfig())
		conf.Update(func(o *conf.Options) { o.Backup.Path = conf.NewDir(filepath.Join(folder, "backup")) })
		Db() // registers the driver
		previous := Path
		Path = filepath.Join(folder, "cisum.db")
		DeferCleanup(func() { Path = previous })
		var err error
		source, err = sql.Open(Driver, Path)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { _ = source.Close() })
		_, err = source.ExecContext(GinkgoT().Context(), "create table t(x); insert into t values (42)")
		Expect(err).ToNot(HaveOccurred())
	})

	It("copies the data, under a name the scheduled backups do not prune", func() {
		path, err := backupBeforeUpgrade(GinkgoT().Context(), source)
		Expect(err).ToNot(HaveOccurred())
		Expect(backupRegex.MatchString(filepath.Base(path))).To(BeFalse())
		saved, err := sql.Open(Driver, path)
		Expect(err).ToNot(HaveOccurred())
		defer saved.Close()
		var x int
		Expect(saved.QueryRowContext(GinkgoT().Context(), "select x from t").Scan(&x)).To(Succeed())
		Expect(x).To(Equal(42))
	})

	It("skips in-memory databases", func() {
		Path = "file::memory:?cache=shared&_foreign_keys=on"
		path, err := backupBeforeUpgrade(GinkgoT().Context(), source)
		Expect(err).ToNot(HaveOccurred())
		Expect(path).To(BeEmpty())
		_, err = os.Stat(filepath.Join(folder, "backup"))
		Expect(err).To(MatchError(os.ErrNotExist))
	})
})

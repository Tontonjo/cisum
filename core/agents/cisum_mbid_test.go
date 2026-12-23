// Cisum v0.12.0 - Top songs for artists whose files have no MusicBrainz id.
package agents

import (
	"context"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/model"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type mbidSource struct{}

func (mbidSource) AgentName() string { return "mbidsource" }
func (mbidSource) GetArtistMBID(context.Context, string, string) (string, error) {
	return "found-mbid", nil
}

type mbidOnly struct{}

func (mbidOnly) AgentName() string { return "mbidonly" }
func (mbidOnly) NeedsArtistMBID()  {}
func (mbidOnly) GetArtistTopSongs(_ context.Context, _, _, mbid string, _ int) ([]Song, error) {
	if mbid == "" {
		return nil, ErrNotFound
	}
	return []Song{{Name: "top of " + mbid}}, nil
}

var _ = Describe("GetArtistTopSongs without MusicBrainz tags", func() {
	It("looks the id up for the agents that need it", func() {
		DeferCleanup(conf.SnapshotConfig())
		conf.Update(func(o *conf.Options) { o.Agents = "mbidonly,mbidsource" })
		Register("mbidsource", func(model.DataStore) Interface { return mbidSource{} })
		Register("mbidonly", func(model.DataStore) Interface { return mbidOnly{} })
		DeferCleanup(func() { delete(Map, "mbidsource"); delete(Map, "mbidonly") })

		songs, err := createAgents(nil, nil).GetArtistTopSongs(GinkgoT().Context(), "id", "Band", "", 5)
		Expect(err).ToNot(HaveOccurred())
		Expect(songs).To(Equal([]Song{{Name: "top of found-mbid"}}))
	})
})

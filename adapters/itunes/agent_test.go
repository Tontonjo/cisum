// Cisum v0.12.0 - Tests of the iTunes agent.
package itunes

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/navidrome/navidrome/core/agents"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/time/rate"
)

func TestITunes(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "iTunes Suite")
}

type fakeStore struct {
	status int
	body   string
}

func (f fakeStore) Do(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: f.status, Body: io.NopCloser(strings.NewReader(f.body))}, nil
}

var _ = Describe("itunes agent", func() {
	albumImages := func(store fakeStore, name string) ([]agents.ExternalImage, error) {
		a := &agent{hc: store, country: "US", limiter: rate.NewLimiter(rate.Inf, 1)}
		return a.GetAlbumImages(GinkgoT().Context(), name, "Band", "")
	}
	store := fakeStore{status: http.StatusOK, body: `{"results":[
		{"collectionName":"Song","artistName":"Another","artworkUrl100":"https://is1.mzstatic.com/a/100x100bb.jpg"},
		{"collectionName":"Song - Single","artistName":"BAND","artworkUrl100":"https://is1.mzstatic.com/b/source/100x100bb.jpg"}]}`}

	It("returns large covers of the album with this artist and title", func() {
		images, err := albumImages(store, "Song")
		Expect(err).ToNot(HaveOccurred())
		Expect(images[0]).To(Equal(agents.ExternalImage{URL: "https://is1.mzstatic.com/b/source/1200x1200bb.jpg", Size: 1200}))
	})

	It("does not take an album with another title", func() {
		_, err := albumImages(store, "Song (Deluxe)")
		Expect(err).To(MatchError(agents.ErrNotFound))
	})

	It("asks to retry later when Apple throttles", func() {
		_, err := albumImages(fakeStore{status: http.StatusForbidden}, "Song")
		Expect(err).To(MatchError(agents.ErrRetryLater))
	})
})

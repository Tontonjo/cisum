// Cisum v0.12.0 - Tests of the MusicBrainz agent.
package musicbrainz

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/core/agents"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/time/rate"
)

func TestMusicBrainz(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "MusicBrainz Suite")
}

// fakeWeb answers each address containing a key with its body; anything else is a 404.
type fakeWeb struct {
	pages    map[string]string
	status   int
	requests []string
}

func (f *fakeWeb) Do(req *http.Request) (*http.Response, error) {
	address := req.URL.Host + req.URL.Path + "?" + req.URL.Query().Encode()
	f.requests = append(f.requests, address)
	res := &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: req}
	if f.status != 0 {
		res.StatusCode = f.status
		return res, nil
	}
	for key, body := range f.pages {
		if strings.Contains(address, key) {
			res.StatusCode = http.StatusOK
			res.Body = io.NopCloser(strings.NewReader(body))
		}
	}
	return res, nil
}

const (
	relations = `{"relations":[{"type":"discogs","url":{"resource":"https://www.discogs.com/artist/1"}},{"type":"wikidata","url":{"resource":"https://www.wikidata.org/wiki/Q42"}}]}`
	entity    = `{"entities":{"Q42":{"claims":{"P18":[{"rank":"normal","mainsnak":{"datavalue":{"value":"Old one.jpg"}}},{"rank":"preferred","mainsnak":{"datavalue":{"value":"Band live 2020.jpg"}}}]},"sitelinks":{"enwiki":{"title":"Band"},"frwiki":{"title":"Band (groupe)"}}}}}`
)

var _ = Describe("musicbrainz agent", func() {
	var web *fakeWeb
	var a *agent

	BeforeEach(func() {
		DeferCleanup(conf.SnapshotConfig())
		conf.Update(func(o *conf.Options) {
			o.MusicBrainz.BaseURL = "https://musicbrainz.org/ws/2"
			o.MusicBrainz.Languages = []string{"fr", "en"}
		})
		web = &fakeWeb{pages: map[string]string{}}
		a = newAgent(nil, web)
		a.client.limiter = rate.NewLimiter(rate.Inf, 1)
	})

	Describe("GetArtistMBID", func() {
		It("accepts a name only one artist has, ignoring accents and case", func() {
			web.pages["/artist?"] = `{"artists":[{"id":"m1","name":"Beyoncé","score":100},{"id":"m2","name":"Beyonce Tribute","score":95}]}`
			Expect(a.GetArtistMBID(GinkgoT().Context(), "", "BEYONCE")).To(Equal("m1"))
		})

		It("refuses to choose between namesakes", func() {
			web.pages["/artist?"] = `{"artists":[{"id":"m1","name":"Nirvana","score":100},{"id":"m2","name":"Nirvana","score":98}]}`
			_, err := a.GetArtistMBID(GinkgoT().Context(), "", "Nirvana")
			Expect(err).To(MatchError(agents.ErrNotFound))
		})

		It("searches once, also when nothing is found", func() {
			for range 2 {
				_, err := a.GetArtistMBID(GinkgoT().Context(), "", "Nobody")
				Expect(err).To(MatchError(agents.ErrNotFound))
			}
			Expect(web.requests).To(HaveLen(1))
		})

		It("asks to retry later when throttled, and does not remember it as missing", func() {
			web.status = http.StatusServiceUnavailable
			_, err := a.GetArtistMBID(GinkgoT().Context(), "", "Band")
			Expect(err).To(MatchError(agents.ErrRetryLater))
			web.status = 0
			web.pages["/artist?"] = `{"artists":[{"id":"m1","name":"Band","score":100}]}`
			Expect(a.GetArtistMBID(GinkgoT().Context(), "", "Band")).To(Equal("m1"))
		})
	})

	Describe("mostCredited", func() {
		group := func(title, id, artist string) releaseGroup {
			return releaseGroup{Title: title, ArtistCredit: []artistCredit{{Name: artist, Artist: artistRef{ID: id, Name: artist}}}}
		}
		titles := []string{"Nevermind", "In Utero"}

		It("tells namesakes apart by the albums of the library", func() {
			groups := []releaseGroup{group("Nevermind", "uk", "Nirvana"), group("Nevermind", "us", "Nirvana"), group("In Utero", "us", "Nirvana")}
			Expect(mostCredited(groups, "Nirvana", titles)).To(Equal("us"))
		})
		It("ignores other names and other titles", func() {
			groups := []releaseGroup{group("Nevermind", "x", "Nirvana Tribute"), group("Bleach", "us", "Nirvana")}
			Expect(mostCredited(groups, "Nirvana", titles)).To(BeEmpty())
		})
		It("does not choose on a tie", func() {
			groups := []releaseGroup{group("Nevermind", "uk", "Nirvana"), group("Nevermind", "us", "Nirvana")}
			Expect(mostCredited(groups, "Nirvana", titles)).To(BeEmpty())
		})
	})

	Describe("Wikidata", func() {
		BeforeEach(func() {
			web.pages["/artist/m1?"] = relations
			web.pages["wikidata.org"] = entity
		})

		It("returns the preferred picture", func() {
			images, err := a.GetArtistImages(GinkgoT().Context(), "", "Band", "m1")
			Expect(err).ToNot(HaveOccurred())
			Expect(images[0]).To(Equal(agents.ExternalImage{URL: "https://commons.wikimedia.org/wiki/Special:FilePath/Band%20live%202020.jpg?width=960", Size: 960}))
		})

		It("returns the biography in the first available language, naming its source", func() {
			web.pages["fr.wikipedia.org"] = `{"query":{"pages":[{"extract":"Band est un groupe."}]}}`
			web.pages["en.wikipedia.org"] = `{"query":{"pages":[{"extract":"Band is a band."}]}}`
			Expect(a.GetArtistBiography(GinkgoT().Context(), "", "Band", "m1")).To(Equal("Band est un groupe. (Wikipedia, CC BY-SA 4.0)"))
			delete(web.pages, "fr.wikipedia.org")
			Expect(a.GetArtistBiography(GinkgoT().Context(), "", "Band", "m1")).To(HavePrefix("Band is a band."))
		})

		It("copes with the empty lists Wikidata writes for empty objects", func() {
			web.pages["wikidata.org"] = `{"entities":{"Q42":{"claims":[],"sitelinks":{"enwiki":{"title":"Band"}}}}}`
			_, err := a.GetArtistImages(GinkgoT().Context(), "", "Band", "m1")
			Expect(err).To(MatchError(agents.ErrNotFound))
			web.pages["en.wikipedia.org"] = `{"query":{"pages":[{"extract":"Band is a band."}]}}`
			Expect(a.GetArtistBiography(GinkgoT().Context(), "", "Band", "m1")).To(HavePrefix("Band is a band."))
		})
	})

	Describe("GetAlbumImages", func() {
		It("uses the front cover of the release group with this title and artist", func() {
			web.pages["/release-group?"] = `{"release-groups":[
				{"id":"g1","title":"Album (live)","artist-credit":[{"name":"Band","artist":{"id":"m1","name":"Band"}}]},
				{"id":"g2","title":"album","artist-credit":[{"name":"Band","artist":{"id":"m1","name":"Band"}}]}]}`
			web.pages["coverartarchive.org/release-group/g2"] = `{"images":[{"front":false,"image":"http://x/back.jpg"},
				{"front":true,"image":"http://x/front.jpg","thumbnails":{"250":"http://x/250.jpg","1200":"http://x/1200.jpg"}}]}`
			images, err := a.GetAlbumImages(GinkgoT().Context(), "Album", "Band", "")
			Expect(err).ToNot(HaveOccurred())
			Expect(images).To(Equal([]agents.ExternalImage{{URL: "https://x/1200.jpg", Size: 1200}, {URL: "https://x/250.jpg", Size: 250}}))
		})
	})

	It("lists what tells namesakes apart for the manual choice", func() {
		web.pages["/artist?"] = `{"artists":[{"id":"m1","name":"Nirvana","type":"Group","country":"US","disambiguation":"1980s grunge band","life-span":{"begin":"1987"}}]}`
		Expect(a.SearchArtistCandidates(GinkgoT().Context(), "Nirvana", 5)).To(Equal([]agents.ArtistCandidate{{
			ID: "m1", MBID: "m1", Name: "Nirvana", URL: "https://musicbrainz.org/artist/m1", Details: "Group, US, 1987, 1980s grunge band"}}))
	})
})

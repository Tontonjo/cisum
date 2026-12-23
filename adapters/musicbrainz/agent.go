// Cisum v0.12.0 - MusicBrainz agent, a source without account nor key added because Deezer may close its public
// API and Last.fm metadata now needs a paid account. MusicBrainz identifies the artist, which gives:
//   - its MusicBrainz id, needed by ListenBrainz (similar artists, top songs)
//   - its Wikidata entry: picture (Wikimedia Commons) and biography (Wikipedia)
//   - album covers (Cover Art Archive)
//
// Files without MusicBrainz tags are supported: see findArtist for how homonyms are told apart.
package musicbrainz

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/core/agents"
	"github.com/navidrome/navidrome/db/sqlb"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/utils/cache"
	"github.com/navidrome/navidrome/utils/httpclient"
	"github.com/navidrome/navidrome/utils/str"
)

const (
	agentName          = "musicbrainz"
	artistURL          = "https://musicbrainz.org/artist/"
	artistSearchLimit  = 10
	releaseSearchLimit = 25
	maxAlbumsCompared  = 5  // local albums used to recognize an artist
	minNameScore       = 90 // MusicBrainz search score (0-100) accepted when only the name is known

	// The picture, biography and link of an artist are asked separately: found (and missing) data is kept a while.
	cacheTTL  = 12 * time.Hour
	cacheSize = 5000
)

// Widths Wikimedia serves without generating a new thumbnail.
var commonsWidths = []int{960, 500, 250}

type agent struct {
	ds        model.DataStore
	client    *client
	languages []string
	artists   cache.SimpleCache[string, string]        // local artist id or name -> MusicBrainz id ("" = not found)
	items     cache.SimpleCache[string, *wikidataItem] // MusicBrainz id -> Wikidata entry (nil = none)
}

var (
	_ agents.ArtistMBIDRetriever       = (*agent)(nil)
	_ agents.ArtistURLRetriever        = (*agent)(nil)
	_ agents.ArtistImageRetriever      = (*agent)(nil)
	_ agents.ArtistBiographyRetriever  = (*agent)(nil)
	_ agents.AlbumImageRetriever       = (*agent)(nil)
	_ agents.ArtistCandidatesRetriever = (*agent)(nil)
)

func newAgent(ds model.DataStore, hc httpDoer) *agent {
	opts := cache.Options{SizeLimit: cacheSize, DefaultTTL: cacheTTL}
	return &agent{
		ds:        ds,
		client:    newClient(conf.Server().MusicBrainz.BaseURL, hc),
		languages: conf.Server().MusicBrainz.Languages,
		artists:   cache.NewSimpleCache[string, string](opts),
		items:     cache.NewSimpleCache[string, *wikidataItem](opts),
	}
}

func (a *agent) AgentName() string { return agentName }

func (a *agent) GetArtistMBID(ctx context.Context, id, name string) (string, error) {
	return a.findArtist(ctx, id, name, "")
}

func (a *agent) GetArtistURL(ctx context.Context, id, name, mbid string) (string, error) {
	mbid, err := a.findArtist(ctx, id, name, mbid)
	if err != nil {
		return "", err
	}
	return artistURL + mbid, nil
}

func (a *agent) GetArtistImages(ctx context.Context, id, name, mbid string) ([]agents.ExternalImage, error) {
	item, err := a.findItem(ctx, id, name, mbid)
	if err != nil {
		return nil, err
	}
	if item.Image == "" {
		return nil, agents.ErrNotFound
	}
	res := make([]agents.ExternalImage, len(commonsWidths))
	for i, width := range commonsWidths {
		res[i] = agents.ExternalImage{URL: commonsFileURL + url.PathEscape(item.Image) + "?width=" + sqlb.Int(width).String(), Size: width}
	}
	return res, nil
}

func (a *agent) GetArtistBiography(ctx context.Context, id, name, mbid string) (string, error) {
	item, err := a.findItem(ctx, id, name, mbid)
	if err != nil {
		return "", err
	}
	for _, lang := range a.languages {
		title := item.Wikipedia[lang]
		if title == "" {
			continue
		}
		intro, err := a.client.wikipediaIntro(ctx, lang, title)
		if errors.Is(err, agents.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		// The license of Wikipedia asks to name the source
		return intro + " (Wikipedia, CC BY-SA 4.0)", nil
	}
	return "", agents.ErrNotFound
}

func (a *agent) GetAlbumImages(ctx context.Context, name, artist, mbid string) ([]agents.ExternalImage, error) {
	if mbid != "" {
		cover, err := a.client.frontCover(ctx, "release", mbid)
		if err == nil {
			return coverImages(cover), nil
		}
		if !errors.Is(err, agents.ErrNotFound) {
			return nil, err
		}
	}
	if name == "" || artist == "" {
		return nil, agents.ErrNotFound
	}
	groups, err := a.client.searchReleaseGroups(ctx, artist, []string{name}, releaseSearchLimit)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if !sameName(g.Title, name) || !creditedTo(g, artist) {
			continue
		}
		cover, err := a.client.frontCover(ctx, "release-group", g.ID)
		if errors.Is(err, agents.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return coverImages(cover), nil
	}
	return nil, agents.ErrNotFound
}

// SearchArtistCandidates lists the MusicBrainz artists matching name, for manual matching.
func (a *agent) SearchArtistCandidates(ctx context.Context, name string, limit int) ([]agents.ArtistCandidate, error) {
	found, err := a.client.searchArtists(ctx, name, limit)
	if err != nil && !errors.Is(err, agents.ErrNotFound) {
		return nil, err
	}
	res := make([]agents.ArtistCandidate, len(found))
	for i, f := range found {
		details := slices.DeleteFunc([]string{f.Type, f.Country, f.LifeSpan.Begin, f.Disambiguation}, func(s string) bool { return s == "" })
		res[i] = agents.ArtistCandidate{ID: f.ID, MBID: f.ID, Name: f.Name, URL: artistURL + f.ID, Details: strings.Join(details, ", ")}
	}
	return res, nil
}

// findArtist returns the MusicBrainz id of a local artist, by order of trust: the choice of an admin, the id
// known by the caller (file tags), the artist credited on the albums of the library, then the name alone.
// The name alone is only accepted when a single artist has it: no information is better than a namesake's.
func (a *agent) findArtist(ctx context.Context, id, name, mbid string) (string, error) {
	if pin, ok := agents.GetArtistPin(ctx, a.ds, id, agentName); ok {
		if pin.None || pin.ID == "" {
			return "", agents.ErrNotFound
		}
		return pin.ID, nil
	}
	if mbid != "" {
		return mbid, nil
	}
	if strings.TrimSpace(name) == "" {
		return "", agents.ErrNotFound
	}
	key := cmp.Or(id, name)
	if found, err := a.artists.Get(key); err == nil {
		if found == "" {
			return "", agents.ErrNotFound
		}
		return found, nil
	}
	found, err := a.searchArtist(ctx, id, name)
	if err != nil && !errors.Is(err, agents.ErrNotFound) {
		return "", err
	}
	_ = a.artists.Add(key, found)
	log.Debug(ctx, "MusicBrainz artist lookup", "artist", name, "mbid", found)
	return found, err
}

func (a *agent) searchArtist(ctx context.Context, id, name string) (string, error) {
	if titles := a.localAlbums(ctx, id); len(titles) > 0 {
		groups, err := a.client.searchReleaseGroups(ctx, name, titles, releaseSearchLimit)
		if err != nil && !errors.Is(err, agents.ErrNotFound) {
			return "", err
		}
		if found := mostCredited(groups, name, titles); found != "" {
			return found, nil
		}
	}
	candidates, err := a.client.searchArtists(ctx, name, artistSearchLimit)
	if err != nil {
		return "", err
	}
	var match string
	for _, c := range candidates {
		if c.Score < minNameScore || !sameName(c.Name, name) {
			continue
		}
		if match != "" {
			log.Debug(ctx, "Several MusicBrainz artists have this name, none is used", "artist", name)
			return "", agents.ErrNotFound
		}
		match = c.ID
	}
	if match == "" {
		return "", agents.ErrNotFound
	}
	return match, nil
}

// localAlbums returns titles of the library credited to the artist.
func (a *agent) localAlbums(ctx context.Context, id string) []string {
	if id == "" || a.ds == nil {
		return nil
	}
	albums, err := a.ds.Album().GetAll(ctx, model.QueryOptions{
		Filters: sqlb.Eq{"album.album_artist_id": id, "album.missing": false}, Sort: "name", Max: maxAlbumsCompared,
	})
	if err != nil {
		log.Warn(ctx, "MusicBrainz: could not read the albums of the artist", "id", id, err)
		return nil
	}
	titles := make([]string, 0, len(albums))
	for _, al := range albums {
		// A self-titled album proves nothing more than the name, but is still a title to search
		if al.Name != "" && al.Name != consts.UnknownAlbum {
			titles = append(titles, str.Clear(al.Name))
		}
	}
	return titles
}

// mostCredited returns the artist called name credited on most of the titles, "" when there is none.
// Two homonyms credited on as many titles are not told apart.
func mostCredited(groups []releaseGroup, name string, titles []string) string {
	matched := map[string]map[string]struct{}{} // artist id -> titles
	for _, g := range groups {
		i := slices.IndexFunc(titles, func(t string) bool { return sameName(t, g.Title) })
		if i < 0 {
			continue
		}
		for _, c := range g.ArtistCredit {
			if !sameName(c.Name, name) && !sameName(c.Artist.Name, name) {
				continue
			}
			if matched[c.Artist.ID] == nil {
				matched[c.Artist.ID] = map[string]struct{}{}
			}
			matched[c.Artist.ID][titles[i]] = struct{}{}
		}
	}
	best, bestCount, tie := "", 0, false
	for id, t := range matched {
		switch {
		case len(t) > bestCount:
			best, bestCount, tie = id, len(t), false
		case len(t) == bestCount:
			tie = true
		}
	}
	if tie {
		return ""
	}
	return best
}

// findItem returns the Wikidata entry of an artist, ErrNotFound when it has none.
func (a *agent) findItem(ctx context.Context, id, name, mbid string) (*wikidataItem, error) {
	mbid, err := a.findArtist(ctx, id, name, mbid)
	if err != nil {
		return nil, err
	}
	item, err := a.items.Get(mbid)
	if err != nil {
		var wikidata string
		wikidata, err = a.client.artistWikidataID(ctx, mbid)
		if err == nil {
			item, err = a.client.wikidataItem(ctx, wikidata)
		}
		if err != nil && !errors.Is(err, agents.ErrNotFound) {
			return nil, err
		}
		_ = a.items.Add(mbid, item)
	}
	if item == nil {
		return nil, agents.ErrNotFound
	}
	return item, nil
}

func coverImages(cover *coverImage) []agents.ExternalImage {
	var res []agents.ExternalImage
	for _, size := range []int{1200, 500, 250} {
		if u := cover.Thumbnails[sqlb.Int(size).String()]; u != "" {
			res = append(res, agents.ExternalImage{URL: secure(u), Size: size})
		}
	}
	if len(res) == 0 && cover.Image != "" {
		res = append(res, agents.ExternalImage{URL: secure(cover.Image), Size: 1200})
	}
	return res
}

// secure upgrades the http links of Cover Art Archive answers.
func secure(u string) string {
	if rest, ok := strings.CutPrefix(u, "http://"); ok {
		return "https://" + rest
	}
	return u
}

func creditedTo(g releaseGroup, artist string) bool {
	return slices.ContainsFunc(g.ArtistCredit, func(c artistCredit) bool {
		return sameName(c.Name, artist) || sameName(c.Artist.Name, artist)
	})
}

// sameName compares names regardless of case, accents, punctuation and typographic variants.
func sameName(a, b string) bool {
	na, nb := normalize(a), normalize(b)
	if na == "" || nb == "" { // names made of symbols only
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	return na == nb
}

func normalize(s string) string {
	return str.SanitizeFieldForSorting(str.Clear(s))
}

func init() {
	conf.AddHook(func() {
		if !conf.Server().MusicBrainz.Enabled {
			return
		}
		// Agents are built for each call: this one is shared, for its request limit and its caches.
		var once sync.Once
		var shared *agent
		agents.Register(agentName, func(ds model.DataStore) agents.Interface {
			once.Do(func() { shared = newAgent(ds, httpclient.New(consts.DefaultHttpClientTimeOut)) })
			return shared
		})
	})
}

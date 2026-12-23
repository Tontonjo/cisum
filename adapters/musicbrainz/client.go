// Cisum v0.12.0 - HTTP client of the MusicBrainz agent: MusicBrainz, Cover Art Archive, Wikidata and Wikipedia.
// None of them needs an account or a key.
package musicbrainz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/navidrome/navidrome/core/agents"
	"github.com/navidrome/navidrome/log"
	"golang.org/x/time/rate"
)

const (
	coverArtBaseURL = "https://coverartarchive.org"
	wikidataBaseURL = "https://www.wikidata.org/w/api.php"
	commonsFileURL  = "https://commons.wikimedia.org/wiki/Special:FilePath/"

	// MusicBrainz allows one request per second for each client, and blocks those that go faster.
	musicBrainzInterval = 1100 * time.Millisecond
	maxResponseBytes    = 4 << 20
	defaultRetryIn      = 30 * time.Second
)

type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

type client struct {
	hc      httpDoer
	baseURL string
	limiter *rate.Limiter
}

func newClient(baseURL string, hc httpDoer) *client {
	return &client{hc: hc, baseURL: strings.TrimSuffix(baseURL, "/"), limiter: rate.NewLimiter(rate.Every(musicBrainzInterval), 1)}
}

type artistRef struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Score          int    `json:"score"`
	Country        string `json:"country"`
	Type           string `json:"type"`
	Disambiguation string `json:"disambiguation"`
	LifeSpan       struct {
		Begin string `json:"begin"`
	} `json:"life-span"`
}

type artistCredit struct {
	Name   string    `json:"name"`
	Artist artistRef `json:"artist"`
}

type releaseGroup struct {
	ID           string         `json:"id"`
	Title        string         `json:"title"`
	ArtistCredit []artistCredit `json:"artist-credit"`
}

type coverImage struct {
	Image      string            `json:"image"`
	Front      bool              `json:"front"`
	Thumbnails map[string]string `json:"thumbnails"`
}

// wikidataItem is what the agent uses of a Wikidata entity.
type wikidataItem struct {
	Image     string            // file name on Wikimedia Commons, "" when there is no picture
	Wikipedia map[string]string // language -> article title
}

func (c *client) searchArtists(ctx context.Context, name string, limit int) ([]artistRef, error) {
	var res struct {
		Artists []artistRef `json:"artists"`
	}
	q := fmt.Sprintf("artist:%[1]s OR alias:%[1]s", quote(name))
	err := c.musicBrainz(ctx, "/artist", url.Values{"query": {q}, "limit": {strconv.Itoa(limit)}}, &res)
	return res.Artists, err
}

// searchReleaseGroups looks for any of the titles credited to the artist.
func (c *client) searchReleaseGroups(ctx context.Context, artist string, titles []string, limit int) ([]releaseGroup, error) {
	quoted := make([]string, len(titles))
	for i, t := range titles {
		quoted[i] = "releasegroup:" + quote(t)
	}
	var res struct {
		ReleaseGroups []releaseGroup `json:"release-groups"`
	}
	q := fmt.Sprintf("artist:%s AND (%s)", quote(artist), strings.Join(quoted, " OR "))
	err := c.musicBrainz(ctx, "/release-group", url.Values{"query": {q}, "limit": {strconv.Itoa(limit)}}, &res)
	return res.ReleaseGroups, err
}

var wikidataID = regexp.MustCompile(`/(Q\d+)$`)

// artistWikidataID returns the Wikidata id linked to the artist, ErrNotFound when there is none.
func (c *client) artistWikidataID(ctx context.Context, mbid string) (string, error) {
	var res struct {
		Relations []struct {
			Type string `json:"type"`
			URL  struct {
				Resource string `json:"resource"`
			} `json:"url"`
		} `json:"relations"`
	}
	if err := c.musicBrainz(ctx, "/artist/"+url.PathEscape(mbid), url.Values{"inc": {"url-rels"}}, &res); err != nil {
		return "", err
	}
	for _, r := range res.Relations {
		if r.Type != "wikidata" {
			continue
		}
		if m := wikidataID.FindStringSubmatch(r.URL.Resource); m != nil {
			return m[1], nil
		}
	}
	return "", agents.ErrNotFound
}

func (c *client) wikidataItem(ctx context.Context, id string) (*wikidataItem, error) {
	var res struct {
		Entities map[string]struct {
			Claims struct {
				Image []struct {
					Rank     string `json:"rank"`
					MainSnak struct {
						DataValue struct {
							Value string `json:"value"`
						} `json:"datavalue"`
					} `json:"mainsnak"`
				} `json:"P18"`
			} `json:"claims"`
			SiteLinks map[string]struct {
				Title string `json:"title"`
			} `json:"sitelinks"`
		} `json:"entities"`
	}
	params := url.Values{"action": {"wbgetentities"}, "ids": {id}, "props": {"claims|sitelinks"}, "format": {"json"}}
	err := c.get(ctx, wikidataBaseURL+"?"+params.Encode(), &res)
	// Wikidata writes an empty object as [], which decodes as a type error but leaves the rest usable
	if _, empty := errors.AsType[*json.UnmarshalTypeError](err); err != nil && !empty {
		return nil, err
	}
	if len(res.Entities) == 0 {
		return nil, agents.ErrNotFound
	}
	item := &wikidataItem{Wikipedia: map[string]string{}}
	for _, entity := range res.Entities { // a single one, under another id when the entry was merged
		for _, img := range entity.Claims.Image {
			if v := img.MainSnak.DataValue.Value; v != "" && (item.Image == "" || img.Rank == "preferred") {
				item.Image = v
			}
		}
		for site, link := range entity.SiteLinks {
			if lang, ok := strings.CutSuffix(site, "wiki"); ok {
				item.Wikipedia[lang] = link.Title
			}
		}
	}
	return item, nil
}

// wikipediaIntro returns the introduction of an article as plain text.
func (c *client) wikipediaIntro(ctx context.Context, lang, title string) (string, error) {
	var res struct {
		Query struct {
			Pages []struct {
				Extract string `json:"extract"`
			} `json:"pages"`
		} `json:"query"`
	}
	params := url.Values{"action": {"query"}, "prop": {"extracts"}, "exintro": {"1"}, "explaintext": {"1"},
		"redirects": {"1"}, "titles": {title}, "format": {"json"}, "formatversion": {"2"}}
	if err := c.get(ctx, "https://"+lang+".wikipedia.org/w/api.php?"+params.Encode(), &res); err != nil {
		return "", err
	}
	if len(res.Query.Pages) == 0 || strings.TrimSpace(res.Query.Pages[0].Extract) == "" {
		return "", agents.ErrNotFound
	}
	return strings.TrimSpace(res.Query.Pages[0].Extract), nil
}

// frontCover returns the front cover of a release or of a release group. entity: "release" or "release-group".
func (c *client) frontCover(ctx context.Context, entity, mbid string) (*coverImage, error) {
	var res struct {
		Images []coverImage `json:"images"`
	}
	if err := c.get(ctx, coverArtBaseURL+"/"+entity+"/"+url.PathEscape(mbid), &res); err != nil {
		return nil, err
	}
	for i := range res.Images {
		if res.Images[i].Front {
			return &res.Images[i], nil
		}
	}
	return nil, agents.ErrNotFound
}

func (c *client) musicBrainz(ctx context.Context, path string, params url.Values, dest any) error {
	// Fails at once when the turn would come after the deadline of the caller, who then retries later.
	if err := c.limiter.Wait(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &agents.RetryLaterError{RetryIn: defaultRetryIn}
	}
	params.Set("fmt", "json")
	return c.get(ctx, c.baseURL+path+"?"+params.Encode(), dest)
}

func (c *client) get(ctx context.Context, address string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	log.Trace(ctx, "Sending MusicBrainz agent request", "url", req.URL)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(dest)
	case http.StatusNotFound:
		return agents.ErrNotFound
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		retryIn := agents.ParseRetryIn(resp.Header.Get("Retry-After"))
		return errors.Join(fmt.Errorf("%s: http status %d", req.URL.Host, resp.StatusCode), &agents.RetryLaterError{RetryIn: max(retryIn, defaultRetryIn)})
	default:
		return fmt.Errorf("%s: http status %d", req.URL.Host, resp.StatusCode)
	}
}

var luceneEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// quote makes a Lucene phrase of s.
func quote(s string) string {
	return `"` + luceneEscaper.Replace(s) + `"`
}

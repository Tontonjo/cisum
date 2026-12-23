// Cisum v0.12.0 - iTunes agent: album covers from the iTunes Search API, without account nor key.
// This API has no artist pictures nor biographies: see the MusicBrainz agent.
package itunes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/core/agents"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/utils/httpclient"
	"github.com/navidrome/navidrome/utils/str"
	"golang.org/x/time/rate"
)

const (
	agentName        = "itunes"
	searchURL        = "https://itunes.apple.com/search"
	searchLimit      = "25"
	requestInterval  = 3 * time.Second // Apple allows about 20 requests per minute
	throttledRetryIn = 2 * time.Minute
	maxResponseBytes = 2 << 20
)

var coverSizes = []int{1200, 600, 300}

type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

type agent struct {
	hc      httpDoer
	country string
	limiter *rate.Limiter
}

var _ agents.AlbumImageRetriever = (*agent)(nil)

type album struct {
	Name    string `json:"collectionName"`
	Artist  string `json:"artistName"`
	Artwork string `json:"artworkUrl100"`
}

func newAgent(hc httpDoer) *agent {
	return &agent{hc: hc, country: conf.Server().ITunes.Country, limiter: rate.NewLimiter(rate.Every(requestInterval), 2)}
}

func (a *agent) AgentName() string { return agentName }

func (a *agent) GetAlbumImages(ctx context.Context, name, artist, _ string) ([]agents.ExternalImage, error) {
	if name == "" || artist == "" {
		return nil, agents.ErrNotFound
	}
	albums, err := a.search(ctx, artist+" "+name)
	if err != nil {
		return nil, err
	}
	for _, al := range albums {
		if al.Artwork == "" || !sameTitle(al.Name, name) || !sameText(al.Artist, artist) {
			continue
		}
		if images := coverImages(al.Artwork); len(images) > 0 {
			return images, nil
		}
	}
	log.Trace(ctx, "Album not found in iTunes", "album", name, "artist", artist, "found", len(albums))
	return nil, agents.ErrNotFound
}

func (a *agent) search(ctx context.Context, term string) ([]album, error) {
	// Fails at once when the turn would come after the deadline of the caller, who then retries later.
	if err := a.limiter.Wait(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &agents.RetryLaterError{RetryIn: requestInterval}
	}
	params := url.Values{"term": {term}, "media": {"music"}, "entity": {"album"}, "limit": {searchLimit}, "country": {a.country}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	log.Trace(ctx, "Sending iTunes request", "url", req.URL)
	resp, err := a.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable: // 403 is how Apple throttles
		return nil, errors.Join(fmt.Errorf("itunes: http status %d", resp.StatusCode), &agents.RetryLaterError{RetryIn: throttledRetryIn})
	default:
		return nil, fmt.Errorf("itunes: http status %d", resp.StatusCode)
	}
	var res struct {
		Results []album `json:"results"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&res)
	return res.Results, err
}

var artworkSize = regexp.MustCompile(`/\d+x\d+(bb)?\.(jpg|png|webp)$`)

// coverImages derives the larger covers from the address of the 100 px one.
func coverImages(artwork string) []agents.ExternalImage {
	if !artworkSize.MatchString(artwork) {
		return nil
	}
	res := make([]agents.ExternalImage, len(coverSizes))
	for i, size := range coverSizes {
		res[i] = agents.ExternalImage{URL: artworkSize.ReplaceAllString(artwork, fmt.Sprintf("/%[1]dx%[1]dbb.jpg", size)), Size: size}
	}
	return res
}

// iTunes adds the kind of release to the titles.
var releaseKind = regexp.MustCompile(`(?i)\s+-\s+(single|ep)$`)

func sameTitle(found, wanted string) bool {
	return sameText(found, wanted) || sameText(releaseKind.ReplaceAllString(found, ""), releaseKind.ReplaceAllString(wanted, ""))
}

func sameText(a, b string) bool {
	na, nb := str.SanitizeFieldForSorting(str.Clear(a)), str.SanitizeFieldForSorting(str.Clear(b))
	if na == "" || nb == "" { // names made of symbols only
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	return na == nb
}

func init() {
	conf.AddHook(func() {
		if !conf.Server().ITunes.Enabled {
			return
		}
		// Agents are built for each call: this one is shared, for its request limit.
		shared := sync.OnceValue(func() *agent { return newAgent(httpclient.New(consts.DefaultHttpClientTimeOut)) })
		agents.Register(agentName, func(model.DataStore) agents.Interface { return shared() })
	})
}

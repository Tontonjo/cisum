// Cisum v0.10.0 - Dynamic playlists: evaluates smart playlist rules without saving anything.
package persistence

import (
	"context"

	. "github.com/navidrome/navidrome/db/sqlb"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/criteria"
)

// PreviewSmartPlaylist evaluates rules for the logged user, exactly like a smart playlist refresh
// (same joins, library filter, sort, limit and offset), but only reads. It returns the number of
// songs the playlist would contain and the ids of the first maxIDs of them, in playlist order.
// Referenced playlists (inPlaylist / notInPlaylist) are used as they currently are, not refreshed.
func (r *playlistRepository) PreviewSmartPlaylist(ctx context.Context, rules criteria.Criteria, maxIDs int) (int64, []string, error) {
	usr := loggedUser(ctx)
	rulesSQL := newSmartPlaylistCriteria(rules, withSmartPlaylistOwner(*usr))
	cond, err := rulesSQL.where()
	if err != nil {
		return 0, nil, err
	}

	// Songs matching the rules, before limit and offset
	countSq := Select("count(*) as count").From("media_file")
	countSq = rulesSQL.applyFilterJoins(countSq, rulesSQL.expressionJoins(), usr.ID)
	countSq = r.applyLibraryFilter(ctx, countSq, "media_file").Where(cond)
	matching, err := r.queryValue[int64](ctx, countSq)
	if err != nil {
		return 0, nil, err
	}
	rulesSQL.ResolveLimit(matching)

	total := matching
	if rulesSQL.Limit > 0 { // a refresh ignores the offset without a limit
		total = min(max(matching-int64(rulesSQL.Offset), 0), int64(rulesSQL.Limit))
	}
	take := min(int64(maxIDs), total)
	if take <= 0 {
		return total, []string{}, nil
	}

	// The very query of a refresh, so songs with equal sort values come in the same order
	sq, err := r.buildSmartPlaylistQuery(ctx, &model.Playlist{}, rulesSQL, usr.ID)
	if err != nil {
		return 0, nil, err
	}
	ids, err := Expr("select media_file_id from (?) order by id limit ?", sq, take).Column[string](ctx, r.db)
	if err != nil {
		return 0, nil, err
	}
	return total, ids, nil
}

package ctrlsubsonic

import (
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jinzhu/gorm"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

type embCache struct {
	mu       sync.RWMutex
	vecs     map[int][]float32
	loadedAt time.Time
	rowCount int
}

var trackEmbCache = &embCache{}

func decodeFloat32LE(b []byte, dim int) []float32 {
	if dim <= 0 || len(b) < dim*4 {
		return nil
	}
	v := make([]float32, dim)
	for i := range dim {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4 : i*4+4]))
	}
	return v
}

func dotFloat32(a, b []float32) float32 {
	if len(a) != len(b) {
		return -1
	}
	var sum float32
	for i := range a {
		sum += a[i] * b[i]
	}
	return sum
}

func (ec *embCache) load(dbc *db.DB, force bool) map[int][]float32 {
	ec.mu.RLock()
	if !force && ec.vecs != nil && time.Since(ec.loadedAt) < 2*time.Minute {
		v := ec.vecs
		ec.mu.RUnlock()
		return v
	}
	ec.mu.RUnlock()

	var cnt int
	if err := dbc.Model(&db.TrackEmbedding{}).Count(&cnt).Error; err != nil {
		return nil
	}

	ec.mu.RLock()
	if !force && ec.vecs != nil && cnt == ec.rowCount {
		v := ec.vecs
		ec.mu.RUnlock()
		return v
	}
	ec.mu.RUnlock()

	var all []db.TrackEmbedding
	if err := dbc.Find(&all).Error; err != nil {
		return nil
	}

	vecs := make(map[int][]float32, len(all))
	for _, e := range all {
		if v := decodeFloat32LE(e.Vec, e.Dim); v != nil {
			vecs[e.TrackID] = v
		}
	}

	ec.mu.Lock()
	ec.vecs = vecs
	ec.rowCount = len(vecs)
	ec.loadedAt = time.Now()
	ec.mu.Unlock()
	return vecs
}

func rankTracksByVec(c *Controller, user *db.User, vecs map[int][]float32, query []float32, exclude map[int]struct{}, count int) ([]*spec.TrackRow, error) {
	type scored struct {
		id  int
		sim float32
	}
	cands := make([]scored, 0, len(vecs))
	for tid, v := range vecs {
		if _, skip := exclude[tid]; skip {
			continue
		}
		cands = append(cands, scored{id: tid, sim: dotFloat32(query, v)})
	}
	if len(cands) == 0 {
		return nil, nil
	}
	sort.Slice(cands, func(i, j int) bool {
		return cands[i].sim > cands[j].sim
	})

	fetchN := count * 3
	if fetchN < 60 {
		fetchN = 60
	}
	if fetchN > len(cands) {
		fetchN = len(cands)
	}
	candIDs := make([]int, fetchN)
	for i := range fetchN {
		candIDs[i] = cands[i].id
	}

	var rows []*spec.TrackRow
	err := c.dbc.
		Scopes(spec.LoadTrackByTags(user.ID)).
		Where("tracks.id IN (?)", candIDs).
		Find(&rows).
		Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}

	byID := make(map[int]*spec.TrackRow, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}

	// Preserve similarity order while spreading artists (max 2 per artist on first pass)
	result := make([]*spec.TrackRow, 0, count)
	overflow := make([]*spec.TrackRow, 0, len(rows))
	artistCount := map[string]int{}
	for _, s := range cands[:fetchN] {
		r, ok := byID[s.id]
		if !ok {
			continue
		}
		ak := strings.ToLower(strings.TrimSpace(r.TagTrackArtist))
		if artistCount[ak] >= 2 {
			overflow = append(overflow, r)
			continue
		}
		artistCount[ak]++
		result = append(result, r)
		if len(result) >= count {
			return result, nil
		}
	}
	for _, r := range overflow {
		result = append(result, r)
		if len(result) >= count {
			break
		}
	}
	return result, nil
}

func getSimilarTracksViaEmbeddings(c *Controller, user *db.User, seedTrackID int, count int) ([]*spec.TrackRow, error) {
	vecs := trackEmbCache.load(c.dbc, false)
	seedVec, ok := vecs[seedTrackID]
	if !ok {
		vecs = trackEmbCache.load(c.dbc, true)
		seedVec, ok = vecs[seedTrackID]
		if !ok {
			return nil, nil
		}
	}
	var seedRow spec.TrackRow
	hasSeed := c.dbc.
		Scopes(spec.LoadTrackByTags(user.ID)).
		Where("tracks.id = ?", seedTrackID).
		First(&seedRow).Error == nil

	exclude := map[int]struct{}{seedTrackID: {}}
	need := count
	if hasSeed && need > 1 {
		need = count - 1
	}
	neighbors, err := rankTracksByVec(c, user, vecs, seedVec, exclude, need)
	if err != nil {
		return nil, err
	}
	if hasSeed {
		return append([]*spec.TrackRow{&seedRow}, neighbors...), nil
	}
	return neighbors, nil
}

func rankTracksByAverageOfIDs(c *Controller, user *db.User, trackIDs []int, count int) ([]*spec.TrackRow, error) {
	if len(trackIDs) == 0 {
		return nil, nil
	}

	vecs := trackEmbCache.load(c.dbc, false)
	var avg []float32
	n := 0
	exclude := make(map[int]struct{}, len(trackIDs))
	for _, tid := range trackIDs {
		exclude[tid] = struct{}{}
		v, ok := vecs[tid]
		if !ok {
			continue
		}
		if avg == nil {
			avg = make([]float32, len(v))
		}
		if len(v) != len(avg) {
			continue
		}
		for i := range v {
			avg[i] += v[i]
		}
		n++
	}
	if n == 0 || avg == nil {
		return nil, nil
	}
	var normSq float64
	for _, x := range avg {
		normSq += float64(x) * float64(x)
	}
	invNorm := float32(1.0 / (math.Sqrt(normSq) + 1e-8))
	for i := range avg {
		avg[i] *= invNorm
	}
	return rankTracksByVec(c, user, vecs, avg, exclude, count)
}

func getSimilarTracksFromArtistViaEmbeddings(c *Controller, user *db.User, artistID int, count int) ([]*spec.TrackRow, error) {
	var trackIDs []int
	c.dbc.Table("track_credits").
		Where("artist_id = ? AND role = ?", artistID, db.RoleArtist).
		Pluck("track_id", &trackIDs)
	return rankTracksByAverageOfIDs(c, user, trackIDs, count)
}

func getSimilarTracksFromAlbumViaEmbeddings(c *Controller, user *db.User, albumID int, count int) ([]*spec.TrackRow, error) {
	var trackIDs []int
	c.dbc.Table("tracks").
		Where("album_id = ?", albumID).
		Pluck("id", &trackIDs)
	return rankTracksByAverageOfIDs(c, user, trackIDs, count)
}

func trackRowsToChildren(c *Controller, params params.Params, user *db.User, tracks []*spec.TrackRow) []*spec.TrackChild {
	trackChildren := make([]*spec.TrackChild, len(tracks))
	client := params.GetOr("c", "")
	transcodeMeta := streamGetTranscodeMeta(c.dbc, user.ID, client)
	for i, track := range tracks {
		trackChildren[i] = spec.NewTrackByTags(client, track, track.Album)
		trackChildren[i].TranscodeMeta = transcodeMeta
	}
	return trackChildren
}

func getSimilarSongsFromTrackEmbeddings(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
	var track db.Track
	err := c.dbc.
		Preload("Album").
		Where("id=?", id.Value).
		First(&track).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, spec.NewError(70, "couldn't find a track with that id")
	}
	if err != nil {
		return nil, spec.NewError(0, "find track: %v", err)
	}

	tracks, err := getSimilarTracksViaEmbeddings(c, user, track.ID, count)
	if err != nil {
		return nil, spec.NewError(0, "error finding similar tracks: %v", err)
	}
	if len(tracks) == 0 {
		return nil, spec.NewError(70, "no similar song could be match with collection in database: %v", track.TagTitle)
	}
	return trackRowsToChildren(c, params, user, tracks), nil
}

func getSimilarSongsFromArtistEmbeddings(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
	var artist db.Artist
	err := c.dbc.
		Where("id=?", id.Value).
		First(&artist).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, spec.NewError(70, "artist with id %q not found", id)
	}
	if err != nil {
		return nil, spec.NewError(0, "find artist: %v", err)
	}

	tracks, err := getSimilarTracksFromArtistViaEmbeddings(c, user, artist.ID, count)
	if err != nil {
		return nil, spec.NewError(0, "error finding similar tracks: %v", err)
	}
	if len(tracks) == 0 {
		return nil, spec.NewError(70, "no similar song could be match with collection in database: %v", artist.Name)
	}
	return trackRowsToChildren(c, params, user, tracks), nil
}

func getSimilarSongsFromAlbumEmbeddings(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
	var album db.Album
	err := c.dbc.
		Where("id=?", id.Value).
		First(&album).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, spec.NewError(70, "couldn't find an album with that id")
	}
	if err != nil {
		return nil, spec.NewError(0, "find album: %v", err)
	}

	tracks, err := getSimilarTracksFromAlbumViaEmbeddings(c, user, album.ID, count)
	if err != nil {
		return nil, spec.NewError(0, "error finding similar tracks: %v", err)
	}
	if len(tracks) == 0 {
		return nil, spec.NewError(70, "no similar songs could be matched with collection in database: %v", album.TagTitle)
	}
	return trackRowsToChildren(c, params, user, tracks), nil
}

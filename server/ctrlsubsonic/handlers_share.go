package ctrlsubsonic

import (
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/djherbis/times"
	"github.com/jinzhu/gorm"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/fileutil"
	"go.senan.xyz/gonic/imageutil"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specidpaths"
)

func (c *Controller) ServeGetShares(r *http.Request) *spec.Response {
	p := r.Context().Value(CtxParams).(params.Params)
	user := r.Context().Value(CtxUser).(*db.User)
	client := p.GetOr("c", "")

	var shares []*db.Share
	q := c.dbc.Preload("User").Order("created_at DESC")
	if !user.IsAdmin {
		q = q.Where("user_id=?", user.ID)
	}
	if err := q.Find(&shares).Error; err != nil {
		return spec.NewError(0, "error finding shares: %v", err)
	}

	sub := spec.NewResponse()
	sub.Shares = &spec.Shares{
		List: make([]*spec.Share, 0, len(shares)),
	}
	for _, share := range shares {
		sub.Shares.List = append(sub.Shares.List, c.buildSpecShare(r, share, user.ID, client))
	}
	return sub
}

func (c *Controller) ServeCreateShare(r *http.Request) *spec.Response {
	p := r.Context().Value(CtxParams).(params.Params)
	user := r.Context().Value(CtxUser).(*db.User)
	client := p.GetOr("c", "")

	ids, err := p.GetIDList("id")
	if err != nil || len(ids) == 0 {
		return spec.NewError(10, "please provide an `id` parameter")
	}

	trackIDs, err := c.resolveShareTrackIDs(user, ids)
	if err != nil {
		return spec.NewError(0, "error resolving shared items: %v", err)
	}
	if len(trackIDs) == 0 {
		return spec.NewError(70, "no media found for given id(s)")
	}

	code, err := generateShareCode()
	if err != nil {
		return spec.NewError(0, "error generating share code: %v", err)
	}

	share := &db.Share{
		Code:        code,
		UserID:      user.ID,
		User:        user,
		Description: p.GetOr("description", ""),
	}
	share.SetItems(trackIDs)

	if exp, err := p.GetTime("expires"); err == nil && exp.UnixMilli() > 0 {
		share.ExpiresAt = &exp
	}

	if err := c.dbc.Create(share).Error; err != nil {
		return spec.NewError(0, "error saving share: %v", err)
	}

	sub := spec.NewResponse()
	sub.Shares = &spec.Shares{
		List: []*spec.Share{c.buildSpecShare(r, share, user.ID, client)},
	}
	return sub
}

func (c *Controller) ServeUpdateShare(r *http.Request) *spec.Response {
	p := r.Context().Value(CtxParams).(params.Params)
	user := r.Context().Value(CtxUser).(*db.User)

	code, err := p.Get("id")
	if err != nil || code == "" {
		return spec.NewError(10, "please provide an `id` parameter")
	}

	var share db.Share
	if err := c.dbc.Where("code=?", code).First(&share).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return spec.NewError(70, "share not found")
		}
		return spec.NewError(0, "error finding share: %v", err)
	}
	if share.UserID != user.ID && !user.IsAdmin {
		return spec.NewError(50, "you arent allowed to update that users share")
	}

	if desc, err := p.Get("description"); err == nil {
		share.Description = desc
	}
	if expStr, err := p.Get("expires"); err == nil {
		ms, err := strconv.ParseInt(expStr, 10, 64)
		if err != nil {
			return spec.NewError(10, "invalid `expires` parameter")
		}
		if ms <= 0 {
			share.ExpiresAt = nil
		} else {
			t := time.UnixMilli(ms)
			share.ExpiresAt = &t
		}
	}

	if err := c.dbc.Save(&share).Error; err != nil {
		return spec.NewError(0, "error updating share: %v", err)
	}
	return spec.NewResponse()
}

func (c *Controller) ServeDeleteShare(r *http.Request) *spec.Response {
	p := r.Context().Value(CtxParams).(params.Params)
	user := r.Context().Value(CtxUser).(*db.User)

	code, err := p.Get("id")
	if err != nil || code == "" {
		return spec.NewError(10, "please provide an `id` parameter")
	}

	var share db.Share
	if err := c.dbc.Where("code=?", code).First(&share).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return spec.NewError(70, "share not found")
		}
		return spec.NewError(0, "error finding share: %v", err)
	}
	if share.UserID != user.ID && !user.IsAdmin {
		return spec.NewError(50, "you arent allowed to delete that users share")
	}

	if err := c.dbc.Delete(&share).Error; err != nil {
		return spec.NewError(0, "error deleting share: %v", err)
	}
	return spec.NewResponse()
}

func (c *Controller) resolveShareTrackIDs(user *db.User, ids []specid.ID) ([]specid.ID, error) {
	seen := make(map[specid.ID]struct{})
	var result []specid.ID
	addTrack := func(id specid.ID) {
		if id.Type != specid.Track || id.Value <= 0 {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}

	for _, id := range ids {
		switch id.Type {
		case specid.Track:
			var count int
			if err := c.dbc.Model(&db.Track{}).Where("id=?", id.Value).Count(&count).Error; err != nil {
				return nil, err
			}
			if count > 0 {
				addTrack(id)
			}
		case specid.Album:
			var tracks []db.Track
			if err := c.dbc.
				Select("id").
				Where("album_id=?", id.Value).
				Order("tag_disc_number, tag_track_number, id").
				Find(&tracks).Error; err != nil {
				return nil, err
			}
			for _, tr := range tracks {
				addTrack(specid.ID{Type: specid.Track, Value: tr.ID})
			}
		case specid.Artist:
			var tracks []db.Track
			if err := c.dbc.
				Select("tracks.id").
				Where("tracks.album_id IN (SELECT album_id FROM album_credits WHERE artist_id=?) OR tracks.id IN (SELECT track_id FROM track_credits WHERE artist_id=?)", id.Value, id.Value).
				Order("tracks.album_id, tracks.tag_disc_number, tracks.tag_track_number, tracks.id").
				Find(&tracks).Error; err != nil {
				return nil, err
			}
			for _, tr := range tracks {
				addTrack(specid.ID{Type: specid.Track, Value: tr.ID})
			}
		case specid.Playlist:
			pl, err := c.playlistStore.Read(playlistIDDecode(id))
			if err != nil {
				continue
			}
			if pl.UserID != user.ID && !pl.IsPublic {
				continue
			}
			for _, itemPath := range pl.Items {
				itemID, err := specidpaths.Lookup(c.dbc, MusicPaths(c.musicPaths), c.podcastsPath, itemPath)
				if err != nil {
					continue
				}
				if itemID.Type == specid.Track {
					addTrack(*itemID)
				}
			}
		}
	}
	return result, nil
}

func (c *Controller) loadShareTracks(share *db.Share, userID int) []*spec.TrackRow {
	itemIDs := share.GetItems()
	if len(itemIDs) == 0 {
		return nil
	}
	intIDs := make([]int, 0, len(itemIDs))
	for _, id := range itemIDs {
		if id.Type == specid.Track && id.Value > 0 {
			intIDs = append(intIDs, id.Value)
		}
	}
	if len(intIDs) == 0 {
		return nil
	}

	var rows []*spec.TrackRow
	if err := c.dbc.
		Scopes(spec.LoadTrackByTags(userID)).
		Where("tracks.id IN (?)", intIDs).
		Find(&rows).Error; err != nil {
		log.Printf("error loading share tracks: %v", err)
		return nil
	}

	byID := make(map[int]*spec.TrackRow, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	ordered := make([]*spec.TrackRow, 0, len(intIDs))
	for _, id := range intIDs {
		if row, ok := byID[id]; ok {
			ordered = append(ordered, row)
		}
	}
	return ordered
}

func (c *Controller) buildSpecShare(r *http.Request, share *db.Share, userID int, client string) *spec.Share {
	username := ""
	if share.User != nil {
		username = share.User.Name
	}
	rows := c.loadShareTracks(share, userID)
	entries := make([]*spec.TrackChild, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, spec.NewTrackByTags(client, row, row.Album))
	}
	return &spec.Share{
		ID:          share.Code,
		URL:         c.shareURL(r, share.Code),
		Username:    username,
		Description: share.Description,
		Created:     share.CreatedAt,
		Expires:     share.ExpiresAt,
		LastVisited: share.LastVisited,
		VisitCount:  share.VisitCount,
		Entries:     entries,
	}
}

func (c *Controller) shareURL(r *http.Request, code string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := firstHeaderVal(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		scheme = proto
	}
	host := r.Host
	if xfh := firstHeaderVal(r.Header.Get("X-Forwarded-Host")); xfh != "" {
		host = xfh
	}
	return fmt.Sprintf("%s://%s%s", scheme, host, c.resolveProxyPath("/share/"+code))
}

func firstHeaderVal(v string) string {
	if v == "" {
		return ""
	}
	first, _, _ := strings.Cut(v, ",")
	return strings.TrimSpace(first)
}

func generateShareCode() (string, error) {
	b := make([]byte, 9)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ShareHandler returns an http.Handler serving public share pages, streams, downloads, and cover art.
// It expects to be mounted with http.StripPrefix("/share", ...).
func (c *Controller) ShareHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", http.HandlerFunc(c.servePublicShare))
	return mux
}

func (c *Controller) lookupActiveShare(code string) (*db.Share, bool) {
	if code == "" {
		return nil, false
	}
	var share db.Share
	if err := c.dbc.Preload("User").Where("code=?", code).First(&share).Error; err != nil {
		return nil, false
	}
	if share.ExpiresAt != nil && time.Now().After(*share.ExpiresAt) {
		return nil, false
	}
	return &share, true
}

func shareContainsTrack(share *db.Share, trackID specid.ID) bool {
	for _, id := range share.GetItems() {
		if id == trackID {
			return true
		}
	}
	return false
}

func (c *Controller) servePublicShare(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.Trim(r.URL.Path, "/")
	if trimmed == "" {
		c.writeShareNotFound(w)
		return
	}
	parts := strings.Split(trimmed, "/")
	code := parts[0]

	share, ok := c.lookupActiveShare(code)
	if !ok {
		c.writeShareNotFound(w)
		return
	}

	switch len(parts) {
	case 1:
		c.servePublicSharePage(w, r, share)
	case 3:
		action := parts[1]
		trackID, err := specid.New(parts[2])
		if err != nil || trackID.Type != specid.Track || !shareContainsTrack(share, trackID) {
			http.NotFound(w, r)
			return
		}
		switch action {
		case "stream":
			slow(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c.servePublicShareAudio(w, r, trackID, false)
			})).ServeHTTP(w, r)
		case "download":
			slow(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c.servePublicShareAudio(w, r, trackID, true)
			})).ServeHTTP(w, r)
		case "cover":
			slow(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c.servePublicShareCover(w, r, share, trackID)
			})).ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func (c *Controller) servePublicShareAudio(w http.ResponseWriter, r *http.Request, trackID specid.ID, download bool) {
	file, err := specidpaths.Locate(c.dbc, trackID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	absPath := file.AbsPath()
	if download {
		filename := filepath.Base(absPath)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	}
	http.ServeFile(w, r, absPath)
}

func (c *Controller) servePublicShareCover(w http.ResponseWriter, r *http.Request, share *db.Share, trackID specid.ID) {
	size := coverDefaultSize
	if s := r.URL.Query().Get("size"); s != "" {
		if parsed, err := strconv.Atoi(s); err == nil && parsed > 0 && parsed <= 2000 {
			size = parsed
		}
	}

	sourcePath, openCover, err := coverFor(c.dbc, c.artistInfoCache, c.playlistStore, c.tagReader, share.UserID, trackID)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	var sourceChanged time.Time
	if sourcePath != "" {
		ts, err := times.Stat(sourcePath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		sourceChanged = ts.ModTime()
		if ts.HasChangeTime() && ts.ChangeTime().After(sourceChanged) {
			sourceChanged = ts.ChangeTime()
		}
	}

	c.coverCache.RLock()
	defer c.coverCache.RUnlock()

	cachePath, err := fileutil.SafeJoin(c.coverCache.Path(), fmt.Sprintf("%s-%d%s", trackID, size, coverCacheExt))
	if err != nil {
		http.NotFound(w, r)
		return
	}

	serve := func(p string) {
		w.Header().Set("Cache-Control", "public, max-age=1209600")
		http.ServeFile(w, r, p) //nolint:gosec // p is contained to the cover cache dir via fileutil.SafeJoin
	}

	if isCachedCoverFresh(cachePath, sourceChanged) {
		_ = os.Chtimes(cachePath, time.Now(), time.Now()) // touch for LRU eviction
		serve(cachePath)
		return
	}

	reader, err := openCover()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer reader.Close()

	img, err := imageutil.DecodeLimit(reader, 4096*4096)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	minSize := min(size, max(img.Bounds().Dx(), img.Bounds().Dy())) // don't upscale
	if minSize != size {
		cachePath, err = fileutil.SafeJoin(c.coverCache.Path(), fmt.Sprintf("%s-%d%s", trackID, minSize, coverCacheExt))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if isCachedCoverFresh(cachePath, sourceChanged) {
			_ = os.Chtimes(cachePath, time.Now(), time.Now()) // touch for LRU eviction
			serve(cachePath)
			return
		}
	}

	resized := imageutil.Fit(img, minSize)

	file, err := os.Create(cachePath) //nolint:gosec // cachePath is contained to the cover cache dir via fileutil.SafeJoin
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := errors.Join(coverCacheEncode(file, resized), file.Close()); err != nil {
		http.NotFound(w, r)
		return
	}

	serve(cachePath)
}

type shareTrackView struct {
	ID          string
	Title       string
	Artist      string
	Album       string
	DurationStr string
	StreamURL   string
	DownloadURL string
	CoverURL    string
	HasCover    bool
}

type sharePageData struct {
	Title       string
	Subtitle    string
	Description string
	OGImage     string
	Tracks      []shareTrackView
}

func (c *Controller) servePublicSharePage(w http.ResponseWriter, r *http.Request, share *db.Share) {
	if r.Method == http.MethodGet {
		now := time.Now()
		_ = c.dbc.Model(share).Updates(map[string]any{
			"visit_count":  gorm.Expr("visit_count + 1"),
			"last_visited": now,
		}).Error
	}

	rows := c.loadShareTracks(share, share.UserID)
	basePath := c.resolveProxyPath("/share/" + share.Code)
	tracks := make([]shareTrackView, 0, len(rows))
	for _, row := range rows {
		tc := spec.NewTrackByTags("", row, row.Album)
		idStr := row.SID().String()
		hasCover := tc.CoverID != nil
		coverURL := ""
		if hasCover {
			coverURL = basePath + "/cover/" + idStr
		}
		tracks = append(tracks, shareTrackView{
			ID:          idStr,
			Title:       tc.Title,
			Artist:      tc.Artist,
			Album:       tc.Album,
			DurationStr: formatDuration(tc.Duration),
			StreamURL:   basePath + "/stream/" + idStr,
			DownloadURL: basePath + "/download/" + idStr,
			CoverURL:    coverURL,
			HasCover:    hasCover,
		})
	}

	title := "Shared Music"
	subtitle := ""
	ogImage := ""
	if len(tracks) == 1 {
		title = tracks[0].Title
		subtitle = tracks[0].Artist
		if tracks[0].Album != "" {
			subtitle += " — " + tracks[0].Album
		}
	} else if len(tracks) > 1 {
		allSameAlbum := tracks[0].Album != ""
		for _, tr := range tracks[1:] {
			if tr.Album != tracks[0].Album {
				allSameAlbum = false
				break
			}
		}
		if allSameAlbum {
			title = tracks[0].Album
			subtitle = tracks[0].Artist
		} else if share.Description != "" {
			title = share.Description
		} else {
			title = fmt.Sprintf("%d Shared Tracks", len(tracks))
		}
	}
	if len(tracks) > 0 && tracks[0].HasCover {
		ogImage = c.shareURL(r, share.Code) + "/cover/" + tracks[0].ID
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := sharePageTmpl.Execute(w, sharePageData{
		Title:       title,
		Subtitle:    subtitle,
		Description: share.Description,
		OGImage:     ogImage,
		Tracks:      tracks,
	}); err != nil {
		log.Printf("error rendering share page: %v", err)
	}
}

func (c *Controller) writeShareNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write(shareNotFoundHTML)
}

func formatDuration(sec int) string {
	if sec < 0 {
		sec = 0
	}
	m := sec / 60
	s := sec % 60
	return fmt.Sprintf("%d:%02d", m, s)
}

//go:embed share.html
var sharePageHTML string

//go:embed share_404.html
var shareNotFoundHTML []byte

var sharePageTmpl = template.Must(template.New("share").Parse(sharePageHTML))

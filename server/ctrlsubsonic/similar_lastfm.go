package ctrlsubsonic

import (
	"errors"
	"log"

	"github.com/jinzhu/gorm"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

func getSimilarSongsFromTrackLastFM(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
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

	similarTracks, err := c.lastFMClient.TrackGetSimilarTracks(track.TagTrackArtist, track.TagTitle)
	if err != nil {
		log.Printf("error fetching similar songs from lastfm: %v", err)
		return nil, spec.NewResponse()
	}

	if len(similarTracks.Tracks) == 0 {
		return nil, spec.NewError(70, "no similar songs found for track: %v", track.TagTitle)
	}

	titleArtistPairs := make([][]any, 0, len(similarTracks.Tracks))
	for _, t := range similarTracks.Tracks {
		titleArtistPairs = append(titleArtistPairs, []any{t.Name, t.Artist.Name})
	}

	var tracks []*spec.TrackRow
	err = c.dbc.
		Scopes(spec.LoadTrackByTags(user.ID)).
		Where("(tracks.tag_title, tracks.tag_track_artist) IN (?)", titleArtistPairs).
		Order(gorm.Expr("random()")).
		Limit(count).
		Find(&tracks).
		Error
	if err != nil {
		return nil, spec.NewError(0, "error finding tracks: %v", err)
	}
	if len(tracks) == 0 {
		return nil, spec.NewError(70, "no similar song could be match with collection in database: %v", track.TagTitle)
	}

	trackChildren := make([]*spec.TrackChild, len(tracks))
	client := params.GetOr("c", "")
	transcodeMeta := streamGetTranscodeMeta(c.dbc, user.ID, client)

	for i, track := range tracks {
		trackChildren[i] = spec.NewTrackByTags(client, track, track.Album)
		trackChildren[i].TranscodeMeta = transcodeMeta
	}

	return trackChildren, nil
}

func getSimilarSongsFromArtistLastFM(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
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

	similarArtists, err := c.lastFMClient.ArtistGetSimilar(artist.Name)
	if err != nil {
		log.Printf("error fetching artist info from lastfm: %v", err)
		return nil, spec.NewResponse()
	}
	if len(similarArtists.Artists) == 0 {
		return nil, spec.NewError(0, "no similar artist found for: %v", artist.Name)
	}

	artistNames := make([]string, len(similarArtists.Artists))
	for i, similarArtist := range similarArtists.Artists {
		artistNames[i] = similarArtist.Name
	}

	var tracks []*spec.TrackRow
	err = c.dbc.
		Scopes(spec.LoadTrackByTags(user.ID)).
		Joins("JOIN track_credits ON track_credits.track_id=tracks.id AND track_credits.role=?", db.RoleArtist).
		Joins("JOIN artists ON artists.id=track_credits.artist_id").
		Where("artists.name IN (?)", artistNames).
		Order(gorm.Expr("random()")).
		Group("tracks.id").
		Limit(count).
		Find(&tracks).
		Error
	if err != nil {
		return nil, spec.NewError(0, "error finding tracks: %v", err)
	}
	if len(tracks) == 0 {
		return nil, spec.NewError(70, "no similar song could be match with collection in database: %v", artist.Name)
	}

	trackChildren := make([]*spec.TrackChild, len(tracks))
	client := params.GetOr("c", "")
	transcodeMeta := streamGetTranscodeMeta(c.dbc, user.ID, client)

	for i, track := range tracks {
		trackChildren[i] = spec.NewTrackByTags(client, track, track.Album)
		trackChildren[i].TranscodeMeta = transcodeMeta
	}

	return trackChildren, nil
}

func getSimilarSongsFromAlbumLastFM(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
	var album db.Album
	err := c.dbc.
		Preload("Tracks").
		Where("id=?", id.Value).
		First(&album).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, spec.NewError(70, "couldn't find an album with that id")
	}
	if err != nil {
		return nil, spec.NewError(0, "find album: %v", err)
	}

	var similarTracks lastfm.SimilarTracks

	for _, albumTrack := range album.Tracks {
		similarTracks, err = c.lastFMClient.TrackGetSimilarTracks(albumTrack.TagTrackArtist, albumTrack.TagTitle)
		if err != nil {
			log.Printf("error fetching similar songs from lastfm: %v", err)
			continue
		}
		if len(similarTracks.Tracks) == 0 {
			log.Printf("no similar songs found for track: %v", albumTrack.TagTitle)
			continue
		}
		break
	}

	if len(similarTracks.Tracks) == 0 {
		return nil, spec.NewError(70, "no similar songs found for album: %v", album.TagTitle)
	}

	titleArtistPairs := make([][]any, 0, len(similarTracks.Tracks))
	for _, t := range similarTracks.Tracks {
		titleArtistPairs = append(titleArtistPairs, []any{t.Name, t.Artist.Name})
	}

	var tracks []*spec.TrackRow
	err = c.dbc.
		Scopes(spec.LoadTrackByTags(user.ID)).
		Where("(tracks.tag_title, tracks.tag_track_artist) IN (?)", titleArtistPairs).
		Order(gorm.Expr("random()")).
		Limit(count).
		Find(&tracks).
		Error
	if err != nil {
		return nil, spec.NewError(0, "error finding tracks: %v", err)
	}
	if len(tracks) == 0 {
		return nil, spec.NewError(70, "no similar songs could be matched with collection in database: %v", album.TagTitle)
	}

	trackChildren := make([]*spec.TrackChild, len(tracks))
	client := params.GetOr("c", "")
	transcodeMeta := streamGetTranscodeMeta(c.dbc, user.ID, client)

	for i, track := range tracks {
		trackChildren[i] = spec.NewTrackByTags(client, track, track.Album)
		trackChildren[i].TranscodeMeta = transcodeMeta
	}

	return trackChildren, nil
}

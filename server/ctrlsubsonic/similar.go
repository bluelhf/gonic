package ctrlsubsonic

import (
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

func getSimilarSongsFromTrack(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
	if tracks, sub := getSimilarSongsFromTrackEmbeddings(c, id, params, user, count); sub == nil && len(tracks) > 0 {
		return tracks, nil
	}
	return getSimilarSongsFromTrackLastFM(c, id, params, user, count)
}

func getSimilarSongsFromArtist(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
	if tracks, sub := getSimilarSongsFromArtistEmbeddings(c, id, params, user, count); sub == nil && len(tracks) > 0 {
		return tracks, nil
	}
	return getSimilarSongsFromArtistLastFM(c, id, params, user, count)
}

func getSimilarSongsFromAlbum(c *Controller, id specid.ID, params params.Params, user *db.User, count int) ([]*spec.TrackChild, *spec.Response) {
	if tracks, sub := getSimilarSongsFromAlbumEmbeddings(c, id, params, user, count); sub == nil && len(tracks) > 0 {
		return tracks, nil
	}
	return getSimilarSongsFromAlbumLastFM(c, id, params, user, count)
}

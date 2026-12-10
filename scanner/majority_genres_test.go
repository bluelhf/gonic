package scanner_test

import (
	"slices"
	"testing"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/mockfs"
	"go.senan.xyz/wrtag/tags/normtag"
)

const (
	albumDir  = "artist-0/album-0"
	albumLeft = "artist-0/"
	albumName = "album-0"
)

func setGenreTrack(mfs *mockfs.MockFS, basename, title, genre string) {
	mfs.SetTrack(albumDir+"/"+basename, func(info *mockfs.TagInfo) {
		normtag.Set(info.Tags, normtag.Artist, "artist-0")
		normtag.Set(info.Tags, normtag.AlbumArtist, "artist-0")
		normtag.Set(info.Tags, normtag.Album, albumName)
		normtag.Set(info.Tags, normtag.Title, title)
		normtag.Set(info.Tags, normtag.Genre, genre)
	})
}

func albumGenres(t *testing.T, mfs *mockfs.MockFS) []string {
	t.Helper()

	var album db.Album
	if err := mfs.DB().Where("left_path=? AND right_path=?", albumLeft, albumName).First(&album).Error; err != nil {
		t.Fatalf("find album: %v", err)
	}

	var names []string
	if err := mfs.DB().
		Table("album_genres").
		Joins("JOIN genres ON genres.id=album_genres.genre_id").
		Where("album_genres.album_id=? AND album_genres.inherited=?", album.ID, false).
		Pluck("genres.name", &names).Error; err != nil {
		t.Fatalf("pluck album genres: %v", err)
	}
	slices.Sort(names)
	return names
}

func assertGenres(t *testing.T, mfs *mockfs.MockFS, want ...string) {
	t.Helper()
	got := albumGenres(t, mfs)
	if !slices.Equal(got, want) {
		t.Fatalf("album genres = %v, want %v", got, want)
	}
}

func TestMajorityGenresIngestion(t *testing.T) {
	t.Parallel()
	mfs := mockfs.New(t)

	setGenreTrack(mfs, "track-0.flac", "t0", "Rock")
	setGenreTrack(mfs, "track-1.flac", "t1", "Rock")
	setGenreTrack(mfs, "track-2.flac", "t2", "Pop")

	mfs.ScanAndClean()
	assertGenres(t, mfs, "Rock")

	setGenreTrack(mfs, "track-0.flac", "t0", "Pop")
	mfs.ScanAndClean()
	assertGenres(t, mfs, "Pop")
}

func TestMajorityGenresDeletion(t *testing.T) {
	t.Parallel()
	mfs := mockfs.New(t)

	setGenreTrack(mfs, "track-0.flac", "t0", "Rock")
	setGenreTrack(mfs, "track-1.flac", "t1", "Rock")
	setGenreTrack(mfs, "track-2.flac", "t2", "Pop")

	mfs.ScanAndClean()
	assertGenres(t, mfs, "Rock")

	mfs.RemoveAll(albumDir + "/track-0.flac")
	mfs.ScanAndClean()
	assertGenres(t, mfs, "Pop", "Rock")

	setGenreTrack(mfs, "track-1.flac", "t1", "Rock")
	mfs.ScanAndClean()
	assertGenres(t, mfs, "Pop", "Rock")
}

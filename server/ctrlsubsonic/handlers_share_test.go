package ctrlsubsonic

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
)

func callShareAPI(t *testing.T, h handlerSubsonic, user *db.User, q url.Values, headers http.Header) *spec.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/rest/test?"+q.Encode(), nil)
	req.Host = "music.example.com"
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	ctx := context.WithValue(req.Context(), CtxUser, user)
	ctx = context.WithValue(ctx, CtxParams, params.New(req))
	return h(req.WithContext(ctx))
}

func TestSharesLifecycleAndPublicPlayer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// 1. getUser advertises shareRole=true
	userResp := callShareAPI(t, f.contr.ServeGetUser, f.alt, url.Values{}, nil)
	if userResp.User == nil || !userResp.User.ShareRole {
		t.Fatalf("expected shareRole=true, got %+v", userResp.User)
	}

	// 2. getShares initially empty
	emptyResp := callShareAPI(t, f.contr.ServeGetShares, f.alt, url.Values{}, nil)
	if emptyResp.Error != nil || emptyResp.Shares == nil || len(emptyResp.Shares.List) != 0 {
		t.Fatalf("expected empty shares, got %+v", emptyResp)
	}

	// 3. createShare for a single track with X-Forwarded-Proto
	fwd := http.Header{"X-Forwarded-Proto": []string{"https"}}
	futureMs := strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)
	createResp := callShareAPI(t, f.contr.ServeCreateShare, f.alt, url.Values{
		"id":          {f.trackAB1.SID().String()},
		"description": {"cool track"},
		"expires":     {futureMs},
	}, fwd)
	if createResp.Error != nil {
		t.Fatalf("createShare error: %+v", createResp.Error)
	}
	if createResp.Shares == nil || len(createResp.Shares.List) != 1 {
		t.Fatalf("expected 1 share, got %+v", createResp.Shares)
	}
	sh := createResp.Shares.List[0]
	if sh.ID == "" {
		t.Fatal("expected non-empty share ID")
	}
	if wantPrefix := "https://music.example.com/share/"; !strings.HasPrefix(sh.URL, wantPrefix) {
		t.Fatalf("unexpected share URL %q, want prefix %q", sh.URL, wantPrefix)
	}
	if sh.Description != "cool track" || sh.Username != f.alt.Name || len(sh.Entries) != 1 {
		t.Fatalf("unexpected share metadata: %+v", sh)
	}
	if sh.Expires == nil {
		t.Fatal("expected non-nil Expires")
	}

	// 4. public share page renders and increments visitCount
	pubHandler := f.contr.ShareHandler()
	rec := httptest.NewRecorder()
	pubHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+sh.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /%s status=%d, body=%s", sh.ID, rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), f.trackAB1.TagTitle) {
		t.Fatalf("expected share page to contain track title %q", f.trackAB1.TagTitle)
	}

	// stream allowed track succeeds; unshared track is 404
	rec = httptest.NewRecorder()
	pubHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+sh.ID+"/stream/"+f.trackAB1.SID().String(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("stream shared track status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	pubHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+sh.ID+"/stream/"+f.trackVA0.SID().String(), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stream unshared track should be 404, got %d", rec.Code)
	}

	// download sets Content-Disposition attachment
	rec = httptest.NewRecorder()
	pubHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+sh.ID+"/download/"+f.trackAB1.SID().String(), nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("download status=%d disposition=%q", rec.Code, rec.Header().Get("Content-Disposition"))
	}

	// 5. getShares reflects visitCount == 1
	listResp := callShareAPI(t, f.contr.ServeGetShares, f.alt, url.Values{}, fwd)
	if len(listResp.Shares.List) != 1 || listResp.Shares.List[0].VisitCount != 1 || listResp.Shares.List[0].LastVisited == nil {
		t.Fatalf("expected visitCount=1 and lastVisited set, got %+v", listResp.Shares.List[0])
	}

	// 6. updateShare clears expiration and updates description
	updResp := callShareAPI(t, f.contr.ServeUpdateShare, f.alt, url.Values{
		"id":          {sh.ID},
		"description": {"updated desc"},
		"expires":     {"0"},
	}, nil)
	if updResp.Error != nil {
		t.Fatalf("updateShare error: %+v", updResp.Error)
	}
	listResp = callShareAPI(t, f.contr.ServeGetShares, f.alt, url.Values{}, fwd)
	if listResp.Shares.List[0].Description != "updated desc" || listResp.Shares.List[0].Expires != nil {
		t.Fatalf("updateShare did not apply: %+v", listResp.Shares.List[0])
	}

	// 7. expired share returns 404
	pastMs := strconv.FormatInt(time.Now().Add(-time.Minute).UnixMilli(), 10)
	_ = callShareAPI(t, f.contr.ServeUpdateShare, f.alt, url.Values{
		"id":      {sh.ID},
		"expires": {pastMs},
	}, nil)
	rec = httptest.NewRecorder()
	pubHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+sh.ID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expired share should return 404, got %d", rec.Code)
	}

	// 8. deleteShare removes share
	delResp := callShareAPI(t, f.contr.ServeDeleteShare, f.alt, url.Values{"id": {sh.ID}}, nil)
	if delResp.Error != nil {
		t.Fatalf("deleteShare error: %+v", delResp.Error)
	}
	listResp = callShareAPI(t, f.contr.ServeGetShares, f.alt, url.Values{}, fwd)
	if len(listResp.Shares.List) != 0 {
		t.Fatalf("expected 0 shares after delete, got %d", len(listResp.Shares.List))
	}
}

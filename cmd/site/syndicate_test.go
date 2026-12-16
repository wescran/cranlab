package main

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/wescran/cranlab/internal/config"
	"github.com/wescran/cranlab/internal/pds"
	"github.com/wescran/cranlab/internal/pds/pdstest"
)

func TestStartupRepairsOnlyWithPassword(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "read only", true: "repair"}[enabled], func(t *testing.T) {
			const did = "did:plc:owner"
			fake := pdstest.New(t, did)
			cfg := config.Config{DID: did, PublicationURI: "at://" + did + "/site.standard.publication/pub", SiteURL: "https://example.invalid", PDSURL: fake.URL, CacheDBPath: filepath.Join(t.TempDir(), "cache.db")}
			repairing, release, repaired := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)
			if enabled {
				cfg.AppPassword = pdstest.Password
				slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/xrpc/com.atproto.repo.putRecord" {
						repairing <- struct{}{}
						select {
						case <-release:
							defer func() { repaired <- struct{}{} }()
						case <-r.Context().Done():
							return
						}
					}
					fake.Config.Handler.ServeHTTP(w, r)
				}))
				t.Cleanup(slow.Close)
				cfg.PDSURL = slow.URL
			}
			fake.Put(pds.DocumentCollection, "post", pds.Document{Type: pds.DocumentCollection, Site: cfg.PublicationURI, Title: "Archived", Path: "/articles/archive"})
			fake.Put(pds.PostCollection, "post", jsontext.Value(`{"$type":"app.bsky.feed.post","embed":{"$type":"app.bsky.embed.external","external":{"uri":"https://example.invalid/articles/archive"}}}`))
			h, stop, err := siteHandler(t.Context(), cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			if enabled {
				select {
				case <-repairing:
				case <-time.After(5 * time.Second):
					t.Fatal("repair did not start")
				}
			}
			await(t, "Article available", func() bool {
				return serveMatches(h, "/articles/archive", http.StatusOK, "", "")
			})
			close(release)
			if enabled {
				select {
				case <-repaired:
				case <-time.After(5 * time.Second):
					t.Fatal("repair did not complete")
				}
			}
			want := writeCounts{}
			if enabled {
				want = writeCounts{logins: 1, puts: 1}
			}
			if got := countWrites(fake.Requests()); got != want {
				t.Fatalf("writes = %+v, want %+v", got, want)
			}
		})
	}
}

type writeCounts struct {
	logins  int
	puts    int
	creates int
	uploads int
}

func countWrites(reqs []url.URL) writeCounts {
	var c writeCounts
	for _, req := range reqs {
		switch req.Path {
		case "/xrpc/com.atproto.server.createSession":
			c.logins++
		case "/xrpc/com.atproto.repo.putRecord":
			c.puts++
		case "/xrpc/com.atproto.repo.createRecord":
			c.creates++
		case "/xrpc/com.atproto.repo.uploadBlob":
			c.uploads++
		}
	}
	return c
}

func checkPage(h http.Handler, path string, wantStatus int, wantBody, forbidBody string) (int, bool) {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	body := rr.Body.String()
	ok := rr.Code == wantStatus &&
		(wantBody == "" || strings.Contains(body, wantBody)) &&
		(forbidBody == "" || !strings.Contains(body, forbidBody))
	return rr.Code, ok
}

func serveMatches(h http.Handler, path string, wantStatus int, wantBody, forbidBody string) bool {
	_, ok := checkPage(h, path, wantStatus, wantBody, forbidBody)
	return ok
}

func requirePage(t *testing.T, h http.Handler, path string, wantStatus int, wantBody, forbidBody string) {
	t.Helper()
	if gotStatus, ok := checkPage(h, path, wantStatus, wantBody, forbidBody); !ok {
		t.Fatalf("GET %s = %d (want %d, contains %q, omits %q)", path, gotStatus, wantStatus, wantBody, forbidBody)
	}
}

type partialSyncFixture struct {
	did             string
	announcementURI string
	announcementCID string
	fake            *pdstest.Server
	cfg             config.Config
}

func newWarmedRepairFixture(t *testing.T) partialSyncFixture {
	t.Helper()
	const (
		did         = "did:plc:owner"
		publication = "at://" + did + "/site.standard.publication/pub"
		siteURL     = "https://example.invalid"
	)
	fake := pdstest.New(t, did)
	cfg := config.Config{
		DID:            did,
		PublicationURI: publication,
		SiteURL:        siteURL,
		PDSURL:         fake.URL,
		CacheDBPath:    filepath.Join(t.TempDir(), "cache.db"),
	}
	fake.Put(pds.DocumentCollection, "post", pds.Document{
		Type:  pds.DocumentCollection,
		Site:  publication,
		Title: "First edition",
		Path:  "/articles/archive",
	})
	announcementCID := fake.Put(pds.PostCollection, "post", jsontext.Value(
		`{"$type":"app.bsky.feed.post","embed":{"$type":"app.bsky.embed.external","external":{"uri":"https://example.invalid/articles/archive"}}}`,
	))
	fake.Put(pds.PostCollection, "warm", jsontext.Value(
		`{"$type":"app.bsky.feed.post","text":"Warm Note"}`,
	))

	// Warm SQLite without credentials so an eligible unlinked Article and a
	// warm Note snapshot already exist before enabling syndication or faults.
	func() {
		h, stop, err := siteHandler(t.Context(), cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		select {
		case <-fake.Subscriptions():
		case <-time.After(5 * time.Second):
			t.Fatal("warm-up did not subscribe")
		}
		await(t, "warm Article snapshot", func() bool {
			return serveMatches(h, "/articles/archive", http.StatusOK, "First edition", "")
		})
		await(t, "warm Note snapshot", func() bool {
			return serveMatches(h, "/notes/warm", http.StatusOK, "Warm Note", "")
		})
	}()
	if got := countWrites(fake.Requests()); got != (writeCounts{}) {
		t.Fatalf("warm-up made unexpected authenticated requests: %+v", got)
	}

	// Update both collections upstream while keeping the unlinked Article
	// eligible for Announcement repair.
	fake.Put(pds.DocumentCollection, "post", pds.Document{
		Type:  pds.DocumentCollection,
		Site:  publication,
		Title: "Second edition",
		Path:  "/articles/archive",
	})
	fake.Put(pds.PostCollection, "fresh", jsontext.Value(
		`{"$type":"app.bsky.feed.post","text":"Fresh Note"}`,
	))

	return partialSyncFixture{
		did:             did,
		announcementURI: "at://" + did + "/" + pds.PostCollection + "/post",
		announcementCID: announcementCID,
		fake:            fake,
		cfg:             cfg,
	}
}

type faultedSite struct {
	handler           http.Handler
	pdsURL            string
	stop              func()
	conn              *websocket.Conn
	secondRefreshHeld <-chan struct{}
	releaseCh         chan struct{}
	releaseOnce       sync.Once
	docScans          atomic.Int64
	postScans         atomic.Int64
	failedScans       atomic.Int64
}

// awaitStartupDone rings the subscription and waits until the second refresh's
// first listRecords request is held at the proxy. StartSync serializes
// refreshes on one goroutine, so holding the second refresh proves the startup
// refresh (and any synchronous syndication run) completed while preventing the
// second refresh from mutating state during assertions.
func (s *faultedSite) awaitStartupDone(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := s.conn.Write(ctx, websocket.MessageBinary, []byte("wake")); err != nil {
		t.Fatalf("ring subscription: %v", err)
	}
	select {
	case <-s.secondRefreshHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out: second serialized refresh held at proxy")
	}
}

func (s *faultedSite) release() {
	s.releaseOnce.Do(func() { close(s.releaseCh) })
}

func startWithCollectionFault(t *testing.T, fx partialSyncFixture, failCollection string) *faultedSite {
	t.Helper()
	secondRefreshHeld := make(chan struct{})
	site := &faultedSite{
		secondRefreshHeld: secondRefreshHeld,
		releaseCh:         make(chan struct{}),
	}
	var docRefreshStarts atomic.Int64
	var holdOnce sync.Once
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/xrpc/com.atproto.repo.listRecords" {
			col := r.URL.Query().Get("collection")
			firstPage := r.URL.Query().Get("cursor") == ""
			if col == pds.DocumentCollection && firstPage {
				if docRefreshStarts.Add(1) >= 2 {
					holdOnce.Do(func() { close(secondRefreshHeld) })
					select {
					case <-site.releaseCh:
					case <-r.Context().Done():
						return
					}
				}
				site.docScans.Add(1)
			}
			if col == pds.PostCollection && firstPage {
				site.postScans.Add(1)
			}
			if failCollection != "" && col == failCollection {
				site.failedScans.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"Unavailable","message":"injected scan fault"}`))
				return
			}
		}
		fx.fake.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	t.Cleanup(site.release)

	cfg := fx.cfg
	cfg.AppPassword = pdstest.Password
	cfg.PDSURL = proxy.URL
	h, stop, err := siteHandler(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	var conn *websocket.Conn
	select {
	case conn = <-fx.fake.Subscriptions():
	case <-time.After(5 * time.Second):
		stop()
		t.Fatal("site did not subscribe")
	}
	site.handler = h
	site.pdsURL = proxy.URL
	site.stop = stop
	site.conn = conn
	return site
}

type pageExpectation struct {
	path       string
	wantStatus int
	wantBody   string
	forbidBody string
}

func TestPartialSyncSkipsSyndication(t *testing.T) {
	faultCases := []struct {
		name           string
		failCollection string
		pages          []pageExpectation
	}{
		{
			name:           "article scan failure",
			failCollection: pds.DocumentCollection,
			pages: []pageExpectation{
				{path: "/notes/fresh", wantStatus: http.StatusOK, wantBody: "Fresh Note"},
				{path: "/notes/warm", wantStatus: http.StatusOK, wantBody: "Warm Note"},
				{path: "/articles/archive", wantStatus: http.StatusOK, wantBody: "First edition", forbidBody: "Second edition"},
			},
		},
		{
			name:           "post scan failure",
			failCollection: pds.PostCollection,
			pages: []pageExpectation{
				{path: "/articles/archive", wantStatus: http.StatusOK, wantBody: "Second edition", forbidBody: "First edition"},
				{path: "/notes/warm", wantStatus: http.StatusOK, wantBody: "Warm Note"},
				{path: "/notes/fresh", wantStatus: http.StatusNotFound},
			},
		},
	}

	for _, tc := range faultCases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newWarmedRepairFixture(t)
			site := startWithCollectionFault(t, fx, tc.failCollection)
			defer site.stop()

			site.awaitStartupDone(t)

			if site.docScans.Load() != 1 || site.postScans.Load() != 1 {
				t.Fatalf("scans before release: docs=%d posts=%d, want 1 each", site.docScans.Load(), site.postScans.Load())
			}
			if site.failedScans.Load() != 1 {
				t.Fatalf("injected scan failures = %d, want 1", site.failedScans.Load())
			}
			for _, page := range tc.pages {
				requirePage(t, site.handler, page.path, page.wantStatus, page.wantBody, page.forbidBody)
			}

			if got := countWrites(fx.fake.Requests()); got != (writeCounts{}) {
				t.Fatalf("%s triggered syndication: %+v", tc.name, got)
			}
			// Keep the unlinked document and matching Announcement readable via getRecord.
			client := pds.New(site.pdsURL, nil)
			doc, err := client.GetDocument(t.Context(), fx.did, "post")
			if err != nil {
				t.Fatalf("GetDocument through faulted PDS: %v", err)
			}
			if doc.Value.BskyPostRef != nil {
				t.Fatalf("unexpected BskyPostRef after %s: %+v", tc.name, doc.Value.BskyPostRef)
			}
			if _, err := client.GetPost(t.Context(), fx.did, "post"); err != nil {
				t.Fatalf("GetPost through faulted PDS: %v", err)
			}
			site.release()
		})
	}

	t.Run("healthy refresh repairs", func(t *testing.T) {
		fx := newWarmedRepairFixture(t)
		site := startWithCollectionFault(t, fx, "")
		defer site.stop()

		site.awaitStartupDone(t)

		if site.docScans.Load() != 1 || site.postScans.Load() != 1 {
			t.Fatalf("scans before release: docs=%d posts=%d, want 1 each", site.docScans.Load(), site.postScans.Load())
		}
		if site.failedScans.Load() != 0 {
			t.Fatalf("unexpected injected scan failures: %d", site.failedScans.Load())
		}
		requirePage(t, site.handler, "/articles/archive", http.StatusOK, "Second edition", "First edition")
		requirePage(t, site.handler, "/notes/fresh", http.StatusOK, "Fresh Note", "")
		requirePage(t, site.handler, "/notes/warm", http.StatusOK, "Warm Note", "")

		wantWrites := writeCounts{logins: 1, puts: 1}
		if got := countWrites(fx.fake.Requests()); got != wantWrites {
			t.Fatalf("healthy refresh writes = %+v, want %+v", got, wantWrites)
		}
		doc, err := pds.New(site.pdsURL, nil).GetDocument(t.Context(), fx.did, "post")
		if err != nil {
			t.Fatalf("GetDocument after healthy refresh: %v", err)
		}
		wantRef := pds.StrongRef{URI: fx.announcementURI, CID: fx.announcementCID}
		if doc.Value.BskyPostRef == nil || *doc.Value.BskyPostRef != wantRef {
			t.Fatalf("upstream BskyPostRef = %+v, want %+v", doc.Value.BskyPostRef, wantRef)
		}
		site.release()
	})
}

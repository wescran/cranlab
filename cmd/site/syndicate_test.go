package main

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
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
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, httptest.NewRequest("GET", "/articles/archive", nil))
				return rr.Code == 200
			})
			close(release)
			if enabled {
				select {
				case <-repaired:
				case <-time.After(5 * time.Second):
					t.Fatal("repair did not complete")
				}
			}
			logins, puts := 0, 0
			for _, req := range fake.Requests() {
				switch req.Path {
				case "/xrpc/com.atproto.server.createSession":
					logins++
				case "/xrpc/com.atproto.repo.putRecord":
					puts++
				}
			}
			want := 0
			if enabled {
				want = 1
			}
			if logins != want || puts != want {
				t.Fatalf("logins=%d puts=%d, want %d each", logins, puts, want)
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

func serveMatches(h http.Handler, path string, wantStatus int, wantBody, forbidBody string) bool {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	body := rr.Body.String()
	return rr.Code == wantStatus &&
		(wantBody == "" || strings.Contains(body, wantBody)) &&
		(forbidBody == "" || !strings.Contains(body, forbidBody))
}

func requirePage(t *testing.T, h http.Handler, path string, wantStatus int, wantBody, forbidBody string) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	body := rr.Body.String()
	if rr.Code != wantStatus ||
		(wantBody != "" && !strings.Contains(body, wantBody)) ||
		(forbidBody != "" && strings.Contains(body, forbidBody)) {
		t.Fatalf("GET %s = %d (want %d, contains %q, omits %q)", path, rr.Code, wantStatus, wantBody, forbidBody)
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

func startWithCollectionFault(t *testing.T, fx partialSyncFixture, failCollection string) (
	h http.Handler,
	stop func(),
	pdsURL string,
	awaitStartupDone func(),
	failedScans *atomic.Int64,
) {
	t.Helper()
	var docRefreshStarts, failed atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/xrpc/com.atproto.repo.listRecords" {
			col := r.URL.Query().Get("collection")
			if col == pds.DocumentCollection && r.URL.Query().Get("cursor") == "" {
				docRefreshStarts.Add(1)
			}
			if failCollection != "" && col == failCollection {
				failed.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"Unavailable","message":"injected scan fault"}`))
				return
			}
		}
		fx.fake.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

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
	// StartSync serializes refreshes on one goroutine, so ringing while the
	// fault stays active and observing the second refresh start proves the
	// startup refresh (and any synchronous syndication run) completed before
	// context cancellation.
	awaitStartupDone = func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := conn.Write(ctx, websocket.MessageBinary, []byte("wake")); err != nil {
			t.Fatalf("ring subscription: %v", err)
		}
		await(t, "second serialized refresh started", func() bool {
			return docRefreshStarts.Load() >= 2
		})
	}
	return h, stop, proxy.URL, awaitStartupDone, &failed
}

func TestPartialSyncSkipsSyndication(t *testing.T) {
	t.Run("article scan failure", func(t *testing.T) {
		fx := newWarmedRepairFixture(t)
		h, stop, pdsURL, awaitStartupDone, failedScans := startWithCollectionFault(t, fx, pds.DocumentCollection)
		defer stop()

		awaitStartupDone()

		if failedScans.Load() == 0 {
			t.Fatal("expected injected Article scan failure")
		}
		requirePage(t, h, "/notes/fresh", http.StatusOK, "Fresh Note", "")
		requirePage(t, h, "/notes/warm", http.StatusOK, "Warm Note", "")
		requirePage(t, h, "/articles/archive", http.StatusOK, "First edition", "Second edition")

		if got := countWrites(fx.fake.Requests()); got != (writeCounts{}) {
			t.Fatalf("article scan failure triggered syndication: %+v", got)
		}
		// Keep the unlinked document and matching Announcement readable via getRecord.
		client := pds.New(pdsURL, nil)
		doc, err := client.GetDocument(t.Context(), fx.did, "post")
		if err != nil {
			t.Fatalf("GetDocument through faulted PDS: %v", err)
		}
		if doc.Value.BskyPostRef != nil {
			t.Fatalf("unexpected BskyPostRef after failed Article scan: %+v", doc.Value.BskyPostRef)
		}
		if _, err := client.GetPost(t.Context(), fx.did, "post"); err != nil {
			t.Fatalf("GetPost through faulted PDS: %v", err)
		}
	})

	t.Run("post scan failure", func(t *testing.T) {
		fx := newWarmedRepairFixture(t)
		h, stop, pdsURL, awaitStartupDone, failedScans := startWithCollectionFault(t, fx, pds.PostCollection)
		defer stop()

		awaitStartupDone()

		if failedScans.Load() == 0 {
			t.Fatal("expected injected post scan failure")
		}
		requirePage(t, h, "/articles/archive", http.StatusOK, "Second edition", "First edition")
		requirePage(t, h, "/notes/warm", http.StatusOK, "Warm Note", "")
		requirePage(t, h, "/notes/fresh", http.StatusNotFound, "", "")

		if got := countWrites(fx.fake.Requests()); got != (writeCounts{}) {
			t.Fatalf("post scan failure triggered syndication: %+v", got)
		}
		// Keep the unlinked document and matching Announcement readable via getRecord.
		client := pds.New(pdsURL, nil)
		doc, err := client.GetDocument(t.Context(), fx.did, "post")
		if err != nil {
			t.Fatalf("GetDocument through faulted PDS: %v", err)
		}
		if doc.Value.BskyPostRef != nil {
			t.Fatalf("unexpected BskyPostRef after failed post scan: %+v", doc.Value.BskyPostRef)
		}
		if _, err := client.GetPost(t.Context(), fx.did, "post"); err != nil {
			t.Fatalf("GetPost through faulted PDS: %v", err)
		}
	})

	t.Run("healthy refresh repairs", func(t *testing.T) {
		fx := newWarmedRepairFixture(t)
		h, stop, pdsURL, awaitStartupDone, failedScans := startWithCollectionFault(t, fx, "")
		defer stop()

		awaitStartupDone()

		if failedScans.Load() != 0 {
			t.Fatalf("unexpected injected scan failures: %d", failedScans.Load())
		}
		requirePage(t, h, "/articles/archive", http.StatusOK, "Second edition", "First edition")
		requirePage(t, h, "/notes/fresh", http.StatusOK, "Fresh Note", "")
		requirePage(t, h, "/notes/warm", http.StatusOK, "Warm Note", "")

		wantWrites := writeCounts{logins: 1, puts: 1}
		if got := countWrites(fx.fake.Requests()); got != wantWrites {
			t.Fatalf("healthy refresh writes = %+v, want %+v", got, wantWrites)
		}
		doc, err := pds.New(pdsURL, nil).GetDocument(t.Context(), fx.did, "post")
		if err != nil {
			t.Fatalf("GetDocument after healthy refresh: %v", err)
		}
		wantRef := pds.StrongRef{URI: fx.announcementURI, CID: fx.announcementCID}
		if doc.Value.BskyPostRef == nil || *doc.Value.BskyPostRef != wantRef {
			t.Fatalf("upstream BskyPostRef = %+v, want %+v", doc.Value.BskyPostRef, wantRef)
		}
	})
}

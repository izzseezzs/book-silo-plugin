package books

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/izzseezzs/book-silo-plugin/internal/chaptarr"
)

const testKey = "secret-key"

// fake is a Chaptarr that answers from fixed text and records what was added.
type fake struct {
	*httptest.Server
	routes map[string]string
	added  map[string]any
	format string
	// adding answers POST /api/v1/book when set.
	adding http.HandlerFunc
	mu     sync.Mutex
	calls  []string
}

func (f *fake) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, call)
}

func newFake(t *testing.T) *fake {
	f := &fake{routes: map[string]string{
		"/api/v1/system/status":  `{"appName":"Chaptarr","version":"0.9"}`,
		"/api/v1/qualityprofile": `[{"id":2,"name":"Audiobook"}]`,
		"/api/v1/rootfolder": `[{"path":"/data/audio","accessible":true,"isEffectiveDefaultAudiobook":true,"audiobookQualityProfileId":2,"audiobookMetadataProfileId":1},
			{"path":"/data/ebooks","accessible":true,"isEffectiveDefaultEbook":true}]`,
		"/api/v1/book/lookup": `[{"title":"Dune","foreignBookId":"gr:1","keep":"me","author":{"authorName":"Frank Herbert"},
			"remoteCover":"https://images.example/x.jpg","images":[{"url":"/MediaCoverProxy/ab12/x.jpg","coverType":"cover"}],"editions":[{"title":"Dune"}],
			"localEbookBooks":[{"id":4,"monitored":true,"hasFiles":true}]},{"title":"Emma","foreignBookId":"gr:2","author":{"authorName":"Jane Austen"}},{"title":"No ID"}]`,
	}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodGet {
			f.mu.Lock()
			f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+string(body))
			f.mu.Unlock()
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/book" {
			if f.adding != nil {
				f.adding(w, r)
				return
			}
			_ = json.Unmarshal(body, &f.added)
			f.format = r.URL.Query().Get("mediaType")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":9,"title":"Dune"}`)
			return
		}
		answer, ok := f.routes[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(f.Close)
	return f
}

func entries(t *testing.T, address, key string) []*pluginv1.ConfigEntry {
	v, err := structpb.NewStruct(map[string]any{"url": address, "api_key": key, "library": "Audiobooks"})
	if err != nil {
		t.Fatal(err)
	}
	return []*pluginv1.ConfigEntry{{Key: configKey, Value: v}}
}

func server(t *testing.T, f *fake) *Server {
	s := NewForDevelopment()
	s.Configure(entries(t, f.URL, testKey))
	return s
}

func call(t *testing.T, s *Server, role, method, path, body string, q map[string]any) (int, string) {
	t.Helper()
	return callAs(t, s, 1, role, method, path, body, q)
}

func callAs(t *testing.T, s *Server, user int, role, method, path, body string, q map[string]any) (int, string) {
	t.Helper()
	fields, _ := structpb.NewStruct(q)
	res, err := s.Pages().Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: method, Path: path, Body: []byte(body), Query: fields,
		Headers: map[string]string{"X-Silo-User-Id": strconv.Itoa(user), "X-Silo-User-Name": "user" + strconv.Itoa(user), "X-Silo-User-Role": role, "Content-Type": "application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	return int(res.GetStatusCode()), string(res.GetBody())
}

func TestAccess(t *testing.T) {
	routes := [][2]string{{"GET", "/books"}, {"GET", "/api/setup"}, {"GET", "/api/search"}, {"GET", "/api/books"}, {"GET", "/api/queue"},
		{"GET", "/api/cover/7/cover.jpg"}, {"POST", "/api/add"}, {"POST", "/api/find/7"},
		{"POST", "/api/cancel/2026-12-0123456789abcdef"}, {"POST", "/api/seen"}, {"GET", "/api/mine"}, {"GET", "/api/job"}, {"GET", "/api/ping"}}
	libs := func(names ...string) func(context.Context, int) ([]*pluginv1.Library, error) {
		return func(_ context.Context, id int) ([]*pluginv1.Library, error) {
			if id != 1 {
				t.Errorf("asked about user %d", id)
			}
			out := []*pluginv1.Library{}
			for _, n := range names {
				out = append(out, &pluginv1.Library{Name: n})
			}
			return out, nil
		}
	}
	broken := func(context.Context, int) ([]*pluginv1.Library, error) { return nil, errors.New("down") }
	for name, c := range map[string]struct {
		list func(context.Context, int) ([]*pluginv1.Library, error)
		role string
		want int
	}{
		"other libraries": {libs("Movies", "Audiobooks 2"), "user", 403},
		"no libraries":    {libs(), "user", 403},
		"silo is down":    {broken, "user", 503},
		"not connected":   {librariesOf, "user", 503},
		"has the library": {libs("Movies", "Audiobooks"), "user", 0},
		"admin":           {broken, "admin", 0},
	} {
		s := server(t, newFake(t))
		s.gate.list = c.list
		for _, r := range routes {
			code, body := call(t, s, c.role, r[0], r[1], "", nil)
			refused := code == 403 || code == 503
			if refused != (c.want != 0) || (c.want != 0 && code != c.want) {
				t.Errorf("%s: %s %s: %d %.80s", name, r[0], r[1], code, body)
			}
		}
	}
	// Without a verified user nothing is served, whatever the role says.
	res, _ := server(t, newFake(t)).Pages().Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: "/api/queue",
		Headers: map[string]string{"X-Silo-User-Role": "admin"}})
	if res.GetStatusCode() != 403 {
		t.Errorf("no user: %d", res.GetStatusCode())
	}
}

func TestAccessIsForgotten(t *testing.T) {
	asked, name := 0, "Audiobooks"
	g := newGate()
	g.list = func(context.Context, int) ([]*pluginv1.Library, error) {
		asked++
		return []*pluginv1.Library{{Name: name}}, nil
	}
	check := func(want bool, times int) {
		t.Helper()
		if got, err := g.allows(context.Background(), 1); got != want || err != nil || asked != times {
			t.Errorf("%v %v, asked %d", got, err, asked)
		}
	}
	check(true, 1)
	name = "Movies"
	check(true, 1)
	g.known[1] = decision{true, time.Now().Add(-time.Second)}
	check(false, 2)
	g.use("movies")
	check(true, 3)
	// Without a library in the settings, the default one counts.
	g.use("")
	check(false, 4)
	g.use("")
	name = "Audiobooks"
	check(true, 5)
}

func TestUsersSeeNoServerDetails(t *testing.T) {
	s := server(t, newFake(t))
	s.gate.list = func(context.Context, int) ([]*pluginv1.Library, error) {
		return []*pluginv1.Library{{Name: "Audiobooks"}}, nil
	}
	if code, body := call(t, s, "user", "GET", "/api/setup", "", nil); code != 200 || strings.Contains(body, "/data") || !strings.Contains(body, "Ask an admin") {
		t.Errorf("%d %s", code, body)
	}
	if code, _ := call(t, s, "user", "GET", "/api/search", "", map[string]any{"term": "dune"}); code != 200 {
		t.Errorf("search: %d", code)
	}
	if code, body := call(t, s, "user", "POST", "/api/add", `{"id":"gr:2","format":"ebook"}`, nil); code != 409 || strings.Contains(body, "/data") {
		t.Errorf("ebook: %d %s", code, body)
	}
	if code, body := call(t, s, "user", "POST", "/api/add", `{"id":"gr:1","format":"audiobook"}`, nil); code != 200 {
		t.Errorf("audiobook: %d %s", code, body)
	}
	s.Configure(entries(t, "http://127.0.0.1:1", testKey))
	if code, body := call(t, s, "user", "GET", "/api/queue", "", nil); code != 502 || strings.Contains(body, "127.0.0.1") {
		t.Errorf("down: %d %s", code, body)
	}
}

func TestSearchThenAdd(t *testing.T) {
	f := newFake(t)
	s := server(t, f)
	if code, _ := call(t, s, "admin", "POST", "/api/add", `{"id":"gr:1","format":"audiobook"}`, nil); code != 409 {
		t.Fatalf("add before search: %d", code)
	}
	code, body := call(t, s, "admin", "GET", "/api/search", "", map[string]any{"term": "dune"})
	var got struct{ Items []row }
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != 200 || len(got.Items) != 2 {
		t.Fatalf("search: %d %s", code, body)
	}
	if r := got.Items[0]; r.Cover != "https://images.example/x.jpg" || r.Formats["ebook"] != "downloaded" || r.Formats["audiobook"] != "" {
		t.Errorf("row: %+v", r)
	}
	if code, body := call(t, s, "admin", "POST", "/api/add", `{"id":"gr:1","format":"audiobook"}`, nil); code != 200 {
		t.Fatalf("add: %d %s", code, body)
	}
	author := f.added["author"].(map[string]any)
	options := author["addOptions"].(map[string]any)
	if f.format != "audiobook" || f.added["keep"] != "me" || f.added["audiobookMonitored"] != true || f.added["ebookMonitored"] != false {
		t.Errorf("book: %v", f.added)
	}
	if options["monitor"] != "specificBook" || options["searchForMissingBooks"] != false || author["audiobookMonitorNewItems"] != "none" ||
		author["audiobookRootFolderPath"] != "/data/audio" || author["ebookRootFolderPath"] != nil {
		t.Errorf("author: %v", author)
	}
	if f.added["editions"].([]any)[0].(map[string]any)["monitored"] != true {
		t.Error("no monitored edition")
	}
	// The ebook folder has no profiles, so nothing may be sent.
	f.added = nil
	if code, body := call(t, s, "admin", "POST", "/api/add", `{"id":"gr:2","format":"ebook"}`, nil); code != 409 || !strings.Contains(body, "profiles") || f.added != nil {
		t.Errorf("ebook: %d %s", code, body)
	}
}

func TestCovers(t *testing.T) {
	const site = "https://images.example/1.jpg"
	for name, c := range map[string]struct {
		book chaptarr.Book
		want string
	}{
		"stored":      {chaptarr.Book{Images: []chaptarr.Image{{URL: "/base/MediaCover/Books/7/cover.jpeg?v=2", CoverType: "cover"}}}, "api/cover/7/cover-500.jpeg"},
		"search":      {chaptarr.Book{RemoteCover: site, Images: []chaptarr.Image{{URL: "/base/MediaCoverProxy/ab/1.jpg", CoverType: "cover"}}}, site},
		"not stored":  {chaptarr.Book{Images: []chaptarr.Image{{URL: "/base/MediaCoverProxy/book/7/1.jpg", RemoteURL: site, CoverType: "cover"}}}, site},
		"plain http":  {chaptarr.Book{RemoteCover: "http://images.example/1.jpg"}, site},
		"not a site":  {chaptarr.Book{RemoteCover: "javascript:alert(1)"}, ""},
		"climbs out":  {chaptarr.Book{Images: []chaptarr.Image{{URL: "/base/MediaCover/Books/../x.jpg", CoverType: "cover"}}}, ""},
		"nothing yet": {chaptarr.Book{}, ""},
	} {
		if got := coverURL(c.book, "/base"); got != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
	for _, path := range []string{"/api/cover/7/../../config/host", "/api/cover/x/cover.jpg", "/api/cover/7/cover.json"} {
		if code, _ := call(t, server(t, newFake(t)), "admin", "GET", path, "", nil); code != 404 {
			t.Errorf("%s: %d", path, code)
		}
	}
}

func TestSettingsCheck(t *testing.T) {
	f := newFake(t)
	check := func(address, key string) *pluginv1.TestConfigurationResponse {
		res, err := New().Checks().TestConfiguration(context.Background(), &pluginv1.TestConfigurationRequest{Config: entries(t, address, key)})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if !check(f.URL+"/", testKey).GetOk() {
		t.Error("good settings refused")
	}
	if r := check(f.URL, "wrong-key"); r.GetOk() || r.GetFieldErrors()["api_key"] == "" || strings.Contains(r.String(), "wrong-key") {
		t.Errorf("bad key: %v", r)
	}
	if r := check("chaptarr:8789", testKey); r.GetOk() || r.GetFieldErrors()["url"] == "" {
		t.Errorf("bad url: %v", r)
	}
	f.routes["/api/v1/system/status"] = `{"appName":"Radarr"}`
	if check(f.URL, testKey).GetOk() {
		t.Error("Radarr accepted")
	}
}

func TestRefusedKeyIsNotASessionError(t *testing.T) {
	f := newFake(t)
	s := New()
	s.Configure(entries(t, f.URL, "wrong"))
	if code, body := call(t, s, "admin", "GET", "/api/setup", "", nil); code != 502 || !strings.Contains(body, "API key") {
		t.Errorf("%d %s", code, body)
	}
	if code, _ := call(t, New(), "admin", "GET", "/api/setup", "", nil); code != 503 {
		t.Errorf("unconfigured: %d", code)
	}
}

func TestChanges(t *testing.T) {
	at := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	event := func(id int, kind, imported, path, source string) chaptarr.Event {
		e := chaptarr.Event{ID: id, Type: kind, Date: at.Add(time.Duration(id) * time.Second)}
		e.Data.ImportedPath, e.Data.Path, e.Data.SourcePath = imported, path, source
		return e
	}
	events := []chaptarr.Event{
		event(9, "bookFileRenamed", "", "/data/audio/A/New/1.m4b", "/data/audio/A/Old/1.m4b"),
		event(8, "bookFileImported", "/data/audio/loose.m4b", "", ""),
		event(7, "bookFileImported", "/data/audio/A/Book/02.mp3", "", ""),
		event(6, "bookFileImported", "/data/audio/A/Book/01.mp3", "", ""),
		event(5, "bookFileImported", "/data/audio/A/Seen/01.mp3", "", ""),
		event(4, "grabbed", "", "", ""),
	}
	gone := event(10, "bookFileDeleted", "", "", "")
	gone.SourceTitle = "/data/audio/A/Gone/1.mp3"
	events = append([]chaptarr.Event{gone}, events...)
	changes, next := changesFrom(events, marker{date: at.Add(5 * time.Second), id: 5}, []chaptarr.RootFolder{{Path: "/data/audio/"}})
	got := []string{}
	for _, c := range changes {
		got = append(got, strings.TrimPrefix(c.GetScope().String(), "SCAN_SOURCE_CHANGE_SCOPE_")+" "+c.GetSourcePath())
	}
	want := "SUBTREE /data/audio/A/Gone,SUBTREE /data/audio/A/New,FILE /data/audio/A/Old/1.m4b,FILE /data/audio/loose.m4b,SUBTREE /data/audio/A/Book"
	if strings.Join(got, ",") != want {
		t.Errorf("got  %s\nwant %s", strings.Join(got, ","), want)
	}
	if next.id != 10 {
		t.Errorf("next: %v", next)
	}
	if again, same := changesFrom(events, next, nil); len(again) != 0 || same != next {
		t.Errorf("repeat: %v %v", again, same)
	}
}

func TestPollStartsFromNow(t *testing.T) {
	f := newFake(t)
	f.routes["/api/v1/history"] = `{"records":[{"id":7,"eventType":"bookFileImported","date":"2026-12-28T09:00:07Z","data":{"importedPath":"/data/audio/A/B/1.mp3"}}]}`
	f.routes["/api/v1/history/since"] = `[{"id":8,"eventType":"bookFileImported","date":"2026-12-28T09:10:00Z","data":{"ImportedPath":"/data/audio/A/C/1.mp3"}}]`
	scans := server(t, f).Scans()
	first, err := scans.PollChanges(context.Background(), &pluginv1.PollChangesRequest{})
	if err != nil || len(first.GetChanges()) != 0 || first.GetNextMarker() != "2026-12-28T09:00:07Z|7" {
		t.Fatalf("first: %v %v", first, err)
	}
	second, err := scans.PollChanges(context.Background(), &pluginv1.PollChangesRequest{Marker: first.GetNextMarker()})
	if err != nil || len(second.GetChanges()) != 1 || second.GetChanges()[0].GetSourcePath() != "/data/audio/A/C" {
		t.Fatalf("second: %v %v", second, err)
	}
}

func TestDownload(t *testing.T) {
	d := describeDownload(chaptarr.QueueItem{Title: "rel", Size: 200, SizeLeft: 50, State: "downloading", Status: "paused", Health: "warning"}, "")
	if d.Percent != 75 || d.State != "paused" || d.Problem == "" {
		t.Errorf("%+v", d)
	}
}

func TestOnlyJSONChangesThings(t *testing.T) {
	s := server(t, newFake(t))
	for kind, want := range map[string]int{"text/plain": 415, "": 415, "application/x-www-form-urlencoded": 415,
		"application/json-ish": 415, "application/json; charset=utf-8": 409} {
		res, err := s.Pages().Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: "/api/add",
			Body:    []byte(`{"id":"gr:1","format":"audiobook"}`),
			Headers: map[string]string{"X-Silo-User-Id": "1", "X-Silo-User-Role": "admin", "Content-Type": kind}})
		if err != nil || int(res.GetStatusCode()) != want {
			t.Errorf("%q: %d %v", kind, res.GetStatusCode(), err)
		}
	}
}

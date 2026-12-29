package books

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// shelf serves some new books to search for, and answers adds with book IDs
// from 101.
func shelf(t *testing.T, titles int) (*fake, *Server) {
	f := newFake(t)
	found := []string{}
	for i := range titles {
		found = append(found, fmt.Sprintf(`{"title":"Book %d","foreignBookId":"gr:%d","author":{"authorName":"A"}}`, i, i))
	}
	f.routes["/api/v1/book/lookup"] = "[" + strings.Join(found, ",") + "]"
	f.routes["/api/v1/queue"] = `{"totalRecords":0,"records":[]}`
	next := 100
	f.adding = func(w http.ResponseWriter, _ *http.Request) {
		next++
		_, _ = fmt.Fprintf(w, `{"id":%d,"title":"Book"}`, next)
	}
	return f, server(t, f)
}

func search(t *testing.T, s *Server, user int, role string) {
	t.Helper()
	if code, body := callAs(t, s, user, role, "GET", "/api/search", "", map[string]any{"term": "book"}); code != 200 {
		t.Fatalf("search: %d %s", code, body)
	}
}

func add(t *testing.T, s *Server, user int, role string, id int) (int, string) {
	t.Helper()
	return callAs(t, s, user, role, "POST", "/api/add", fmt.Sprintf(`{"id":"gr:%d","format":"audiobook"}`, id), nil)
}

type listed struct {
	Items       []row
	New         int
	Limit, Used int
}

func mine(t *testing.T, s *Server, user int, role string) listed {
	t.Helper()
	code, body := callAs(t, s, user, role, "GET", "/api/mine", "", nil)
	var out listed
	if err := json.Unmarshal([]byte(body), &out); err != nil || code != 200 {
		t.Fatalf("mine: %d %s", code, body)
	}
	return out
}

func TestMonthlyLimit(t *testing.T) {
	_, s := shelf(t, 14)
	s.actions.max = 100
	now := time.Now()
	s.ledger.now = func() time.Time { return now }
	search(t, s, 2, "user")
	for i := range 10 {
		if code, body := add(t, s, 2, "user", i); code != 200 {
			t.Fatalf("add %d: %d %s", i, code, body)
		}
	}
	code, body := add(t, s, 2, "user", 10)
	if code != 429 || !strings.Contains(body, `"n":10`) {
		t.Errorf("11th: %d %s", code, body)
	}
	if m := mine(t, s, 2, "user"); m.Used != 10 || m.Limit != 10 || len(m.Items) != 10 {
		t.Errorf("mine: %d of %d, %d items", m.Used, m.Limit, len(m.Items))
	}
	// The limit is per account, and admins have none.
	search(t, s, 3, "user")
	if code, _ := add(t, s, 3, "user", 11); code != 200 {
		t.Errorf("other account: %d", code)
	}
	search(t, s, 2, "admin")
	if code, _ := add(t, s, 2, "admin", 12); code != 200 {
		t.Errorf("admin: %d", code)
	}
	now = now.AddDate(0, 1, 5)
	if code, body := add(t, s, 2, "user", 13); code != 200 {
		t.Errorf("next month: %d %s", code, body)
	}
}

func TestMonthlySetting(t *testing.T) {
	for want, v := range map[int]any{0: 0, 3: 3, 4: " 4 ", defaultMonthly: "", 5: 5.0} {
		value, _ := structpb.NewStruct(map[string]any{"monthly_limit": v})
		if got := monthlyOf([]*pluginv1.ConfigEntry{{Key: configKey, Value: value}}); got != want {
			t.Errorf("%v: %d", v, got)
		}
	}
	if monthlyOf(nil) != defaultMonthly {
		t.Error("unset")
	}
}

func TestSearchesAreSlowedDown(t *testing.T) {
	_, s := shelf(t, 1)
	for range 5 {
		search(t, s, 2, "user")
	}
	term := map[string]any{"term": "book"}
	if code, body := callAs(t, s, 2, "user", "GET", "/api/search", "", term); code != 429 || !strings.Contains(body, "{n} seconds") {
		t.Errorf("6th: %d %s", code, body)
	}
	for _, other := range []struct {
		user int
		role string
	}{{3, "user"}, {2, "admin"}} {
		if code, _ := callAs(t, s, other.user, other.role, "GET", "/api/search", "", term); code != 200 {
			t.Errorf("%v: %d", other, code)
		}
	}
	l, now := newLimiter(2), time.Now()
	if l.take(1, now) != 0 || l.take(1, now.Add(10*time.Second)) != 0 || l.take(1, now.Add(20*time.Second)) != 41 || l.take(1, now.Add(61*time.Second)) != 0 {
		t.Error("limiter")
	}
}

func TestWhoSeesWhat(t *testing.T) {
	f, s := shelf(t, 3)
	search(t, s, 2, "user")
	search(t, s, 3, "user")
	add(t, s, 2, "user", 0) // book 101
	add(t, s, 3, "user", 1) // book 102
	f.routes["/api/v1/book"] = `[{"id":101,"title":"Book 0","monitored":true,"hasFiles":true},{"id":102,"title":"Book 1","monitored":true}]`
	f.routes["/api/v1/queue"] = `{"totalRecords":1,"records":[{"id":7,"bookId":102,"size":100,"sizeleft":40,"status":"downloading"}]}`

	m := mine(t, s, 2, "user")
	if len(m.Items) != 1 || m.Items[0].Title != "Book 0" || m.Items[0].State != "downloaded" || !m.Items[0].New || m.New != 1 || m.Items[0].Cancel {
		t.Errorf("user 2: %+v", m)
	}
	if o := mine(t, s, 3, "user"); len(o.Items) != 1 || o.Items[0].State != "downloading" || o.Items[0].Percent != 60 || !o.Items[0].Cancel || o.New != 0 {
		t.Errorf("user 3: %+v", o)
	}
	all := mine(t, s, 9, "admin")
	if len(all.Items) != 2 || all.Items[0].By != "user3" || all.Items[1].By != "user2" || all.New != 0 {
		t.Errorf("admin: %+v", all)
	}
	// Someone else cannot mark a book as seen, its owner can.
	ids := fmt.Sprintf(`{"ids":[%q]}`, m.Items[0].Request)
	callAs(t, s, 3, "user", "POST", "/api/seen", ids, nil)
	if mine(t, s, 2, "user").New != 1 {
		t.Error("seen by another account")
	}
	callAs(t, s, 2, "user", "POST", "/api/seen", ids, nil)
	if mine(t, s, 2, "user").New != 0 {
		t.Error("still new")
	}
	// The lists name who added a book only to admins and that person.
	f.routes["/api/v1/book/paged"] = `{"totalCount":2,"records":[{"id":102,"title":"Book 1","monitored":true},{"id":5,"title":"Other","monitored":true}]}`
	for _, c := range []struct {
		user int
		role string
		by   string
	}{{2, "user", ""}, {3, "user", "user3"}, {9, "admin", "user3"}} {
		_, body := callAs(t, s, c.user, c.role, "GET", "/api/books", "", map[string]any{"view": "wanted"})
		var got listed
		_ = json.Unmarshal([]byte(body), &got)
		if len(got.Items) != 2 || got.Items[0].By != c.by || got.Items[0].State != "downloading" || got.Items[0].Cancel != (c.by != "") || got.Items[1].State != "wanted" {
			t.Errorf("%s %d: %s", c.role, c.user, body)
		}
	}
}

func TestCancel(t *testing.T) {
	f, s := shelf(t, 4)
	s.actions.max = 100
	search(t, s, 2, "user")
	add(t, s, 2, "user", 0) // book 101
	id := mine(t, s, 2, "user").Items[0].Request
	cancel := func(user int, role, id string) (int, string) {
		return callAs(t, s, user, role, "POST", "/api/cancel/"+id, "{}", nil)
	}
	f.routes["/api/v1/book"] = `[{"id":101,"title":"Book 0","monitored":true}]`
	f.routes["/api/v1/book/monitor"] = `[]`
	f.routes["/api/v1/queue/7"] = `{}`
	f.routes["/api/v1/queue"] = `{"totalRecords":3,"records":[{"id":7,"bookId":101,"downloadId":"x"},{"id":8,"bookId":50,"downloadId":"y"},{"id":9,"bookId":0,"downloadId":"z"}]}`

	if code, _ := cancel(3, "user", id); code != 404 {
		t.Errorf("another account: %d", code)
	}
	if code, body := cancel(2, "user", id); code != 200 || !strings.Contains(body, `"running":false`) {
		t.Errorf("own: %d %s", code, body)
	}
	if !f.called(`PUT /api/v1/book/monitor {"bookIds":[101],"monitored":false}`) || !f.called("DELETE /api/v1/queue/7 ") ||
		f.called("DELETE /api/v1/queue/8 ") || f.called("DELETE /api/v1/queue/9 ") {
		t.Errorf("calls: %q", f.calls)
	}
	if m := mine(t, s, 2, "user"); len(m.Items) != 0 || m.Used != 0 {
		t.Errorf("after: %+v", m)
	}
	if code, _ := cancel(2, "user", id); code != 404 {
		t.Errorf("twice: %d", code)
	}

	// A book that has arrived, or that shares its download, is left alone.
	add(t, s, 2, "user", 1) // book 102
	id = mine(t, s, 2, "user").Items[0].Request
	f.routes["/api/v1/book"] = `[{"id":102,"monitored":true,"hasFiles":true}]`
	if code, _ := cancel(2, "user", id); code != 409 {
		t.Errorf("downloaded: %d", code)
	}
	f.routes["/api/v1/book"] = `[{"id":102,"monitored":true}]`
	f.routes["/api/v1/queue"] = `{"records":[{"id":11,"bookId":102,"downloadId":"x"},{"id":12,"bookId":60,"downloadId":"x"}]}`
	if code, body := cancel(9, "admin", id); code != 200 || !strings.Contains(body, `"running":true`) || f.called("DELETE /api/v1/queue/11 ") {
		t.Errorf("shared download: %d %s", code, body)
	}
}

func TestFailedAddDoesNotCount(t *testing.T) {
	f, s := shelf(t, 2)
	f.adding = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `[{"errorMessage":"/data/audio is full"}]`)
	}
	search(t, s, 2, "user")
	if code, body := add(t, s, 2, "user", 0); code != 422 || strings.Contains(body, "/data") {
		t.Errorf("%d %s", code, body)
	}
	if m := mine(t, s, 2, "user"); m.Used != 0 {
		t.Errorf("used %d", m.Used)
	}
}

func TestPendingAddIsFoundLater(t *testing.T) {
	f, s := shelf(t, 1)
	now := time.Now().Add(-5 * time.Minute)
	s.ledger.now = func() time.Time { return now }
	f.adding = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(202)
		_, _ = io.WriteString(w, `{"pendingId":3}`)
	}
	f.routes["/api/v1/pendingauthorimport"] = `[{"id":3,"overallStatus":"retrying"}]`
	search(t, s, 2, "user")
	if code, body := add(t, s, 2, "user", 0); code != 200 || !strings.Contains(body, `"pending":true`) {
		t.Fatalf("add: %d %s", code, body)
	}
	if m := mine(t, s, 2, "user"); m.Items[0].State != "waiting" || m.Items[0].Cancel {
		t.Errorf("waiting: %+v", m.Items)
	}
	f.routes["/api/v1/pendingauthorimport"] = `[]`
	f.routes["/api/v1/book/lookup"] = `[{"foreignBookId":"gr:0","localAudiobookBooks":[{"id":44,"monitored":true}]}]`
	f.routes["/api/v1/book"] = `[{"id":44,"title":"Book 0","monitored":true}]`
	if m := mine(t, s, 2, "user"); m.Items[0].State != "wanted" || m.Items[0].ID != "44" {
		t.Errorf("found: %+v", m.Items)
	}
}

func TestSlowAddIsAskedForAgain(t *testing.T) {
	f, s := shelf(t, 1)
	s.jobs.wait = 20 * time.Millisecond
	release := make(chan struct{})
	f.adding = func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = io.WriteString(w, `{"id":5}`)
	}
	poll := func(user int, id string) (int, string) {
		return callAs(t, s, user, "user", "GET", "/api/job", "", map[string]any{"id": id})
	}
	// The search itself may be answered late too.
	code, body := callAs(t, s, 2, "user", "GET", "/api/search", "", map[string]any{"term": "book"})
	var job struct{ Job string }
	for code == 202 {
		_ = json.Unmarshal([]byte(body), &job)
		code, body = poll(2, job.Job)
	}
	code, body = add(t, s, 2, "user", 0)
	_ = json.Unmarshal([]byte(body), &job)
	if code != 202 || job.Job == "" {
		t.Fatalf("add: %d %s", code, body)
	}
	if code, _ := poll(3, job.Job); code != 404 {
		t.Errorf("another account: %d", code)
	}
	if code, _ := poll(2, job.Job); code != 202 {
		t.Errorf("too early: %d", code)
	}
	close(release)
	s.jobs.wait = 5 * time.Second
	if code, body := poll(2, job.Job); code != 200 || !strings.Contains(body, `"added":true`) {
		t.Errorf("done: %d %s", code, body)
	}
	if code, _ := poll(2, job.Job); code != 404 {
		t.Errorf("twice: %d", code)
	}
}

func TestDeadSearchIsNamed(t *testing.T) {
	f, s := shelf(t, 0)
	if _, body := callAs(t, s, 2, "user", "GET", "/api/search", "", map[string]any{"term": "book"}); !strings.Contains(body, `"down":true`) {
		t.Errorf("down: %s", body)
	}
	s.searchOK = time.Now().Add(time.Minute)
	if _, body := callAs(t, s, 2, "user", "GET", "/api/search", "", map[string]any{"term": "book"}); !strings.Contains(body, `"down":false`) {
		t.Errorf("no match: %s", body)
	}
	_ = f
}

func TestBooksGoneFromChaptarr(t *testing.T) {
	f := newFake(t)
	f.routes["/api/v1/book/1"], f.routes["/api/v1/book/3"] = `{"id":1}`, `{"id":3}`
	client, _, _ := server(t, f).current()
	// The fake answers 404 for the whole list, as Chaptarr refuses it.
	got, err := client.BooksByID(context.Background(), []int{1, 2, 3})
	if err != nil || len(got) != 2 || got[1].ID != 1 || got[3].ID != 3 {
		t.Errorf("%v %v", got, err)
	}
}

func TestLanguageOfRefusal(t *testing.T) {
	for accept, want := range map[string]string{"sv-SE,sv;q=0.9,en;q=0.8": "Tillbaka", "en-GB,sv;q=0.5": "Back to Silo", "": "Back to Silo", "de,sv": "Tillbaka"} {
		s := server(t, newFake(t))
		s.gate.use("Another")
		res, err := s.Pages().Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: "/books",
			Headers: map[string]string{"X-Silo-User-Id": "2", "X-Silo-User-Role": "user", "Accept-Language": accept}})
		if err != nil || res.GetStatusCode() != 403 || !strings.Contains(string(res.GetBody()), want) {
			t.Errorf("%q: %d %s", accept, res.GetStatusCode(), res.GetBody())
		}
	}
}

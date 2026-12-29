package books

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"time"

	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtimehost"
)

const (
	defaultMonthly = 10
	// Requests older than this many months are no longer listed.
	monthsShown = 12
	// An add without an answer or a book after this long has failed.
	giveUpAfter = 15 * time.Minute
)

var (
	errMonthFull = errors.New("monthly limit reached")
	errRepeated  = errors.New("already requested")
	requestID    = regexp.MustCompile(`^([0-9]{4}-[0-9]{2})-[0-9a-f]{16}$`)
)

// request is one book someone added on the page.
type request struct {
	ID     string    `json:"id"`
	User   int       `json:"user"`
	Name   string    `json:"name,omitempty"`
	Work   string    `json:"work"`
	Title  string    `json:"title"`
	Author string    `json:"author,omitempty"`
	Format string    `json:"format"`
	Cover  string    `json:"cover,omitempty"`
	At     time.Time `json:"at"`
	// Book is Chaptarr's ID, or 0 until Chaptarr has the book.
	Book int `json:"book,omitempty"`
	// Pending is Chaptarr's waiting list entry while it fetches the author.
	Pending   int  `json:"pending,omitempty"`
	Cancelled bool `json:"cancelled,omitempty"`
	Failed    bool `json:"failed,omitempty"`
	// Seen is set once the owner has seen that the book arrived.
	Seen bool `json:"seen,omitempty"`
}

func (r request) counts() bool { return !r.Cancelled && !r.Failed }

// store is Silo's private storage for this plugin.
type store interface {
	read(ctx context.Context, key string) ([]byte, error)
	update(ctx context.Context, key string, change func([]byte) ([]byte, error)) error
}

type siloStore struct{ mu sync.Mutex }

var errNoStore = errors.New("Silo is not connected")

func (s *siloStore) read(ctx context.Context, key string) ([]byte, error) {
	host := sdkruntime.Host()
	if host == nil {
		return nil, errNoStore
	}
	data, _, err := host.ReadInstanceState(ctx, key)
	return data, err
}

func (s *siloStore) update(ctx context.Context, key string, change func([]byte) ([]byte, error)) error {
	host := sdkruntime.Host()
	if host == nil {
		return errNoStore
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := host.UpdateInstanceState(ctx, key, func(current []byte, _ bool) ([]byte, error) { return change(current) })
	if !errors.Is(err, runtimehost.ErrInstanceStateUnversioned) {
		return err
	}
	// Older Silo servers keep no versions. The lock above is then enough,
	// because they run one copy of the plugin.
	current, _, err := host.ReadInstanceState(ctx, key)
	if err != nil {
		return err
	}
	next, err := change(current)
	if err != nil {
		return err
	}
	return host.WriteInstanceState(ctx, key, next)
}

// ledger keeps who added what, in one stored value per calendar month (UTC).
type ledger struct {
	store store
	now   func() time.Time
}

func newLedger() *ledger { return &ledger{store: &siloStore{}, now: time.Now} }

func monthKey(month string) string { return "requests:" + month }

func (l *ledger) month(ctx context.Context, month string) ([]request, error) {
	data, err := l.store.read(ctx, monthKey(month))
	if err != nil || len(data) == 0 {
		return nil, err
	}
	var out []request
	err = json.Unmarshal(data, &out)
	return out, err
}

func (l *ledger) change(ctx context.Context, month string, edit func([]request) ([]request, error)) error {
	return l.store.update(ctx, monthKey(month), func(current []byte) ([]byte, error) {
		var list []request
		if len(current) > 0 {
			if err := json.Unmarshal(current, &list); err != nil {
				return nil, err
			}
		}
		list, err := edit(list)
		if err != nil {
			return nil, err
		}
		return json.Marshal(list)
	})
}

func used(list []request, user int) int {
	n := 0
	for _, r := range list {
		if r.User == user && r.counts() {
			n++
		}
	}
	return n
}

// reserve records a request before Chaptarr is asked, so that two at once
// cannot pass the limit. A max of 0 means no limit.
func (l *ledger) reserve(ctx context.Context, r request, max int) (request, error) {
	now := l.now().UTC()
	month := now.Format("2006-01")
	r.ID, r.At = month+"-"+randomID(), now
	err := l.change(ctx, month, func(list []request) ([]request, error) {
		for _, old := range list {
			if old.Work == r.Work && old.Format == r.Format && old.counts() && now.Sub(old.At) < giveUpAfter {
				return nil, errRepeated
			}
		}
		if max > 0 && used(list, r.User) >= max {
			return nil, errMonthFull
		}
		return append(list, r), nil
	})
	return r, err
}

// edit changes the requests with the given IDs.
func (l *ledger) edit(ctx context.Context, ids []string, change func(*request)) error {
	months := map[string]map[string]bool{}
	for _, id := range ids {
		if m := requestID.FindStringSubmatch(id); m != nil {
			if months[m[1]] == nil {
				months[m[1]] = map[string]bool{}
			}
			months[m[1]][id] = true
		}
	}
	for month, wanted := range months {
		err := l.change(ctx, month, func(list []request) ([]request, error) {
			for i := range list {
				if wanted[list[i].ID] {
					change(&list[i])
				}
			}
			return list, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// recent returns the requests of the last months, newest first.
func (l *ledger) recent(ctx context.Context) ([]request, error) {
	now := l.now().UTC()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	var out []request
	for i := range monthsShown {
		list, err := l.month(ctx, first.AddDate(0, -i, 0).Format("2006-01"))
		if err != nil {
			return nil, err
		}
		for j := len(list) - 1; j >= 0; j-- {
			out = append(out, list[j])
		}
	}
	return out, nil
}

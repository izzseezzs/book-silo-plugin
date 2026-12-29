package books

import (
	"context"
	"errors"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

const (
	// defaultLibrary gives access when the settings name no library.
	defaultLibrary = "Audiobooks"
	// How long an answer from Silo is reused. A page of covers is 50 requests.
	accessFor = 30 * time.Second

	noAccess   = "You don't have access to Books."
	notChecked = "Could not check your access. Try again in a moment."
)

// librariesOf asks Silo which libraries an account may see, with its access
// group applied.
func librariesOf(ctx context.Context, userID int) ([]*pluginv1.Library, error) {
	host := sdkruntime.Host()
	// Silo answers an empty user ID with every library.
	if host == nil || userID <= 0 {
		return nil, errors.New("Silo is not connected")
	}
	return host.ListLibraries(ctx, strconv.Itoa(userID))
}

type decision struct {
	allowed bool
	until   time.Time
}

type gate struct {
	mu sync.Mutex
	// Whoever can see this library may use the plugin.
	library string
	known   map[int]decision
	list    func(ctx context.Context, userID int) ([]*pluginv1.Library, error)
}

func newGate() *gate {
	return &gate{library: defaultLibrary, known: map[int]decision{}, list: librariesOf}
}

func (g *gate) use(library string) {
	if library == "" {
		library = defaultLibrary
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.library, g.known = library, map[int]decision{}
}

// allows reports whether the account can see the library. Errors are not
// remembered, and the caller must refuse on them.
func (g *gate) allows(ctx context.Context, userID int) (bool, error) {
	g.mu.Lock()
	library, last := g.library, g.known[userID]
	g.mu.Unlock()
	if time.Now().Before(last.until) {
		return last.allowed, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	libraries, err := g.list(ctx, userID)
	if err != nil {
		return false, err
	}
	allowed := false
	for _, l := range libraries {
		allowed = allowed || strings.EqualFold(strings.TrimSpace(l.GetName()), library)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.library == library {
		g.known[userID] = decision{allowed, time.Now().Add(accessFor)}
	}
	return allowed, nil
}

// refusal returns nil when the visitor may use the plugin.
func (g *gate) refusal(ctx context.Context, viewer httproute.Viewer, known, page, swedish bool) *pluginv1.HandleHTTPResponse {
	status, message := http.StatusForbidden, noAccess
	if known {
		if viewer.Admin {
			return nil
		}
		allowed, err := g.allows(ctx, viewer.UserID)
		if allowed && err == nil {
			return nil
		}
		if err != nil {
			status, message = http.StatusServiceUnavailable, notChecked
		}
	}
	if !page {
		return fail(status, message)
	}
	lang, title, back := "en", "Books", "Back to Silo"
	if swedish {
		lang, title, back, message = "sv", "Böcker", "Tillbaka till Silo", map[string]string{
			noAccess: "Du har inte tillgång till Böcker.", notChecked: "Din åtkomst kunde inte kontrolleras. Försök igen om en stund."}[message]
	}
	return reply(status, "text/html; charset=utf-8", []byte(`<!doctype html><html lang="`+lang+`"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>`+title+`</title><style>
body{margin:0;min-height:100vh;display:grid;place-content:center;justify-items:center;gap:20px;padding:24px;box-sizing:border-box;
background:#141417;color:#e8e8ec;font:16px/1.5 "Plus Jakarta Sans",system-ui,sans-serif;text-align:center}
h1{font-size:22px;margin:0}a{background:#e8e8ec;color:#141417;padding:10px 20px;border-radius:99px;text-decoration:none;font-weight:600}
</style></head><body><h1>`+html.EscapeString(message)+`</h1><a href="/">`+back+`</a></body></html>`))
}

// Package books implements the plugin: the books page, the settings check and
// the Autoscan source.
package books

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/izzseezzs/book-silo-plugin/internal/chaptarr"
)

const configKey = "chaptarr"

// Server holds the settings the plugin's services share.
type Server struct {
	mu        sync.RWMutex
	client    *chaptarr.Client
	clientErr error
	found     *results
	perMonth  int
	// searchOK is until when the book search is known to work.
	searchOK time.Time

	gate     *gate
	ledger   *ledger
	jobs     *jobs
	searches *limiter
	// actions counts what makes Chaptarr search the indexers.
	actions *limiter
	lookups chan struct{}
}

func New() *Server {
	return &Server{clientErr: chaptarr.ErrNotConfigured, found: newResults(), perMonth: defaultMonthly, gate: newGate(),
		ledger: newLedger(), jobs: newJobs(), searches: newLimiter(5), actions: newLimiter(10), lookups: make(chan struct{}, 4)}
}

func (s *Server) Pages() pluginv1.HttpRoutesServer           { return &pages{s: s} }
func (s *Server) Scans() pluginv1.ScanSourceServer           { return &scans{s: s} }
func (s *Server) Checks() pluginv1.ConfigurationChecksServer { return &checks{} }

func libraryOf(entries []*pluginv1.ConfigEntry) string {
	for _, e := range entries {
		if e.GetKey() == configKey {
			return strings.TrimSpace(e.GetValue().GetFields()["library"].GetStringValue())
		}
	}
	return ""
}

// monthlyOf returns how many books an account may add in a month. 0 is no
// limit.
func monthlyOf(entries []*pluginv1.ConfigEntry) int {
	for _, e := range entries {
		if e.GetKey() != configKey {
			continue
		}
		switch v := e.GetValue().GetFields()["monthly_limit"].GetKind().(type) {
		case *structpb.Value_NumberValue:
			return int(min(max(v.NumberValue, 0), 10000))
		case *structpb.Value_StringValue:
			if n, err := strconv.Atoi(strings.TrimSpace(v.StringValue)); err == nil {
				return min(max(n, 0), 10000)
			}
		}
	}
	return defaultMonthly
}

func settings(entries []*pluginv1.ConfigEntry) (address, key string) {
	for _, e := range entries {
		if e.GetKey() == configKey {
			f := e.GetValue().GetFields()
			return strings.TrimSpace(f["url"].GetStringValue()), strings.TrimSpace(f["api_key"].GetStringValue())
		}
	}
	return "", ""
}

// Configure never fails: a wrong setting is explained on the page and in the
// settings check, and must not stop the plugin from starting.
func (s *Server) Configure(entries []*pluginv1.ConfigEntry) {
	client, err := chaptarr.New(settings(entries))
	s.gate.use(libraryOf(entries))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client, s.clientErr = client, err
	s.perMonth, s.searchOK = monthlyOf(entries), time.Time{}
	s.found = newResults()
}

func (s *Server) current() (*chaptarr.Client, *results, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.client, s.found, s.clientErr
}

func (s *Server) monthly() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.perMonth
}

type checks struct {
	pluginv1.UnimplementedConfigurationChecksServer
}

func (*checks) TestConfiguration(ctx context.Context, req *pluginv1.TestConfigurationRequest) (*pluginv1.TestConfigurationResponse, error) {
	address, key := settings(req.GetConfig())
	missing := map[string]string{}
	if address == "" {
		missing["url"] = "Enter the Chaptarr URL."
	}
	if key == "" {
		missing["api_key"] = "Enter the API key."
	}
	if len(missing) > 0 {
		return &pluginv1.TestConfigurationResponse{Message: "Fill in the URL and the API key.", FieldErrors: missing}, nil
	}
	refuse := func(field string, err error) (*pluginv1.TestConfigurationResponse, error) {
		return &pluginv1.TestConfigurationResponse{Message: err.Error(), FieldErrors: map[string]string{field: err.Error()}}, nil
	}
	client, err := chaptarr.New(address, key)
	if err != nil {
		return refuse("url", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	status, err := client.Status(ctx)
	var answered *chaptarr.StatusError
	if errors.As(err, &answered) && (answered.Status == 401 || answered.Status == 403) {
		return refuse("api_key", err)
	}
	if err != nil {
		return refuse("url", err)
	}
	if !strings.EqualFold(status.AppName, "Chaptarr") {
		return refuse("url", errors.New("That server is not Chaptarr."))
	}
	return &pluginv1.TestConfigurationResponse{Ok: true}, nil
}

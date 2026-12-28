package mode

import (
	"context"
	"strings"
	"testing"

	"github.com/AutumnsGrove/nova/config"
	"github.com/AutumnsGrove/nova/message"
	"github.com/AutumnsGrove/nova/proto"
	"github.com/AutumnsGrove/nova/session"
	"github.com/AutumnsGrove/nova/testkit"
)

// compactNow seeds enough history to have a span to summarise, then compacts.
func compactNow(t *testing.T, s *Server) proto.Response {
	t.Helper()
	s.mu.Lock()
	s.compactor.Settings.KeepRecent = 1
	s.mu.Unlock()
	long := strings.Repeat("word ", 200)
	for _, m := range []message.Message{message.User(long), message.Assistant(long), message.User("next")} {
		if _, err := s.store.Append(session.Entry{Type: session.TypeMessage, Message: msgPtr(m)}); err != nil {
			t.Fatal(err)
		}
	}
	return s.Handle(context.Background(), proto.Command{Type: proto.CmdCompact})
}

// The summary call carries the conversation, so it must go to the provider the
// model belongs to, not to whichever one is the router's default.
func TestServer_CompactionUsesTheModelsProvider(t *testing.T) {
	fake := newGoServer(t)
	s := newGoModeServer(t, fake, false)
	resp := compactNow(t, s)
	if !resp.OK {
		t.Fatalf("compact = %+v", resp.Error)
	}
	if len(fake.sessionHeaders()) != 1 {
		t.Fatalf("OpenCode Go received %d requests, want the summary call", len(fake.sessionHeaders()))
	}
}

func TestServer_CompactionCarriesTheCatalogID(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *Server)
		want   string
	}{
		"startup": {func(*testing.T, *Server) {}, "test/model"},
		"set_model": {func(t *testing.T, s *Server) {
			s.Handle(context.Background(), proto.Command{Type: proto.CmdSetModel, Model: "test/other"})
		}, "test/other"},
		"reload": {func(t *testing.T, s *Server) {
			s.opt.Reload = reloadFrom(func(c *config.Config) { c.Model = "test/reloaded" })
			doReload(t, s)
		}, "test/reloaded"},
	} {
		t.Run(name, func(t *testing.T) {
			s, prov := testServer(t, testkit.Turn{Text: "summary"})
			tc.change(t, s)
			if resp := compactNow(t, s); !resp.OK {
				t.Fatalf("compact = %+v", resp.Error)
			}
			reqs := prov.Requests()
			if len(reqs) != 1 || reqs[0].ModelID != tc.want {
				t.Fatalf("requests = %d, model id = %q, want %q", len(reqs), reqs[0].ModelID, tc.want)
			}
		})
	}
}

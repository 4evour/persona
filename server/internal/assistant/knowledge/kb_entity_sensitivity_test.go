package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestKBAllEntityKindsSensitivityGatingRPCAndHTTP(t *testing.T) {
	f := newFakeHub()
	f.grants = map[string]DocGrant{
		"owner-ext":   docGrant{owner: true},
		"finance-ext": docGrant{categories: []string{"finance"}},
		"plain-ext":   docGrant{},
	}
	s := kbServiceOn(t, f, newKBStore(), t.TempDir(), nil)
	ctx := context.Background()
	e, err := s.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	// Seed sensitive entities across every non-doc kind + a 3-step multi-category doc.
	if _, err := e.ApplyUser(kb.KindProject, "proj-health", kb.UserUpdate{
		Update:              kb.Update{Log: "SensProjHealthToken blood test", Tags: []string{"work"}},
		SensitiveCategories: []string{"health"},
	}); err != nil {
		t.Fatalf("seed proj-health: %v", err)
	}
	// Replace user tags afterwards: add-only SensitiveCategories must remain intact.
	if _, err := e.ApplyUser(kb.KindProject, "proj-health", kb.UserUpdate{
		Update: kb.Update{Tags: []string{"ops"}},
	}); err != nil {
		t.Fatalf("replace proj-health tags: %v", err)
	}
	if _, err := e.ApplyUser(kb.KindProject, "proj-fin", kb.UserUpdate{
		Update:              kb.Update{Log: "SensProjFinToken personal tax"},
		SensitiveCategories: []string{"finance"},
	}); err != nil {
		t.Fatalf("seed proj-fin: %v", err)
	}
	if err := e.Store.PutPerson(&kb.Person{ID: "person-rel", Name: "Jordan", Note: "Initial"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyUser(kb.KindPerson, "person-rel", kb.UserUpdate{
		Update:              kb.Update{Note: "SensPersonRelToken family conflict"},
		SensitiveCategories: []string{"relationships"},
	}); err != nil {
		t.Fatalf("seed person-rel: %v", err)
	}
	if err := e.Store.PutItem(&kb.Item{Kind: kb.KindMeeting, ID: "meet-health", Title: "Checkup Review", At: now, Seen: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyUser(kb.KindMeeting, "meet-health", kb.UserUpdate{
		Update:              kb.Update{Note: "SensMeetHealthToken medical summary"},
		SensitiveCategories: []string{"health"},
	}); err != nil {
		t.Fatalf("seed meet-health: %v", err)
	}
	if err := e.Store.PutItem(&kb.Item{Kind: kb.KindEvent, ID: "event-fin", Title: "Tax Call", At: now, Seen: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyUser(kb.KindEvent, "event-fin", kb.UserUpdate{
		Update:              kb.Update{Note: "SensEventFinToken tax filing"},
		SensitiveCategories: []string{"finance"},
	}); err != nil {
		t.Fatalf("seed event-fin: %v", err)
	}
	if err := e.Store.PutChat(&kb.Chat{ID: "chat-emo", Name: "Private Chat", Kind: "dm", Source: "lark", LastAt: now, Created: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyUser(kb.KindChat, "chat-emo", kb.UserUpdate{
		Update:              kb.Update{Summary: "SensChatEmoToken personal feelings"},
		SensitiveCategories: []string{"emotion"},
	}); err != nil {
		t.Fatalf("seed chat-emo: %v", err)
	}
	// Three-step monotonic doc: health -> finance -> finance again must keep Category="" (owner-only, denied to finance-ext).
	if _, err := e.PutUserDoc(kb.DocWrite{ID: "doc-multi", Title: "Multi Doc", Body: "SensDocMultiToken base"}, now); err != nil {
		t.Fatal(err)
	}
	for _, cat := range []string{"health", "finance", "finance"} {
		if _, err := e.ApplyUser(kb.KindDoc, "doc-multi", kb.UserUpdate{
			Update:              kb.Update{Note: "Updated " + cat},
			SensitiveCategories: []string{cat},
		}); err != nil {
			t.Fatalf("doc-multi step %s: %v", cat, err)
		}
	}

	callRPC := func(ext, method, raw string) (any, error) {
		c := ctx
		if ext != "" {
			c = assistantwire.WithEntriesReader(c, ext)
		}
		out, ok, err := s.Request(c, method, json.RawMessage(raw))
		if !ok {
			t.Fatalf("%s not handled", method)
		}
		return out, err
	}
	rpcNotFound := func(err error) bool {
		var re *rpc.Error
		return errors.As(err, &re) && re.Code == "not_found"
	}
	httpGet := func(ext, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if ext != "" {
			req.Header.Set(assistantwire.RoleHeader, roleExtension)
			req.Header.Set(assistantwire.ExtensionHeader, ext)
		}
		rec := httptest.NewRecorder()
		serveHTTP(s, rec, req)
		return rec
	}

	// 1. plain-ext (no grants) sees NONE of the sensitive entities across kb.get, kb.list, kb.recent, kb.search, or HTTP.
	for _, target := range []struct{ kind, id, token string }{
		{kb.KindProject, "proj-health", "SensProjHealthToken"},
		{kb.KindProject, "proj-fin", "SensProjFinToken"},
		{kb.KindPerson, "person-rel", "SensPersonRelToken"},
		{kb.KindMeeting, "meet-health", "SensMeetHealthToken"},
		{kb.KindEvent, "event-fin", "SensEventFinToken"},
		{kb.KindChat, "chat-emo", "SensChatEmoToken"},
		{kb.KindDoc, "doc-multi", "SensDocMultiToken"},
	} {
		if _, err := callRPC("plain-ext", assistantwire.MethodKBGet, `{"kind":"`+target.kind+`","id":"`+target.id+`"}`); !rpcNotFound(err) {
			t.Fatalf("plain-ext kb.get %s/%s = %v, want not found", target.kind, target.id, err)
		}
		out, err := callRPC("plain-ext", assistantwire.MethodKBList, `{"kind":"`+target.kind+`"}`)
		if err != nil {
			t.Fatalf("plain-ext kb.list %s: %v", target.kind, err)
		}
		if len(out.(assistantwire.KBListResult).Items) != 0 {
			t.Fatalf("plain-ext kb.list %s leaked: %+v", target.kind, out)
		}
		srch, err := callRPC("plain-ext", assistantwire.MethodKBSearch, `{"query":"`+target.token+`"}`)
		if err != nil {
			t.Fatalf("plain-ext kb.search %s: %v", target.token, err)
		}
		if len(srch.(assistantwire.KBSearchResult).Hits) != 0 {
			t.Fatalf("plain-ext kb.search leaked %s: %+v", target.token, srch)
		}
		if rec := httpGet("plain-ext", "/api/v1/kb/"+target.kind+"/"+target.id); rec.Code != http.StatusNotFound {
			t.Fatalf("plain-ext HTTP GET %s/%s = %d, want 404", target.kind, target.id, rec.Code)
		}
		if rec := httpGet("plain-ext", "/api/v1/kb-search?results=1&q="+target.token); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), target.id) {
			t.Fatalf("plain-ext HTTP kb-search leaked %s: %d %s", target.id, rec.Code, rec.Body.String())
		}
	}
	recentOut, err := callRPC("plain-ext", assistantwire.MethodKBRecent, `{"since":"`+now.Add(-time.Hour).Format(time.RFC3339)+`"}`)
	if err != nil || len(recentOut.(assistantwire.KBRecentResult).Items) != 0 {
		t.Fatalf("plain-ext kb.recent leaked: err=%v out=%+v", err, recentOut)
	}
	if _, err := callRPC("plain-ext", assistantwire.MethodKBDay, `{"id":"chat-emo","day":"`+now.Format("2006-01-02")+`"}`); !rpcNotFound(err) {
		t.Fatalf("plain-ext kb.day sensitive chat = %v, want not found", err)
	}
	env, _ := json.Marshal(assistantwire.KBExtensionUpdate{Extension: "plain-ext", Params: json.RawMessage(`{"kind":"projects","id":"proj-health","note":"overwrite"}`)})
	if _, err := callRPC("plain-ext", assistantwire.MethodKBExtensionUpdate, string(env)); !rpcNotFound(err) {
		t.Fatalf("plain-ext kb.extension_update sensitive project = %v, want not found", err)
	}

	// 2. finance-ext CAN read single-category finance entities (proj-fin, event-fin), CANNOT read health/relationships/emotion
	// entities, and CANNOT read the 3-step multi-category doc (doc-multi stayed Category="" fail-closed!).
	if _, err := callRPC("finance-ext", assistantwire.MethodKBGet, `{"kind":"projects","id":"proj-fin"}`); err != nil {
		t.Fatalf("finance-ext kb.get proj-fin: %v", err)
	}
	if _, err := callRPC("finance-ext", assistantwire.MethodKBGet, `{"kind":"events","id":"event-fin"}`); err != nil {
		t.Fatalf("finance-ext kb.get event-fin: %v", err)
	}
	for _, denied := range []struct{ kind, id string }{
		{kb.KindProject, "proj-health"},
		{kb.KindPerson, "person-rel"},
		{kb.KindMeeting, "meet-health"},
		{kb.KindChat, "chat-emo"},
		{kb.KindDoc, "doc-multi"},
	} {
		if _, err := callRPC("finance-ext", assistantwire.MethodKBGet, `{"kind":"`+denied.kind+`","id":"`+denied.id+`"}`); !rpcNotFound(err) {
			t.Fatalf("finance-ext kb.get %s/%s = %v, want not found", denied.kind, denied.id, err)
		}
	}
	// Tag filter "finance" does NOT index SensitiveCategories even for owner-ext.
	ownerTagged, err := callRPC("owner-ext", assistantwire.MethodKBList, `{"kind":"projects","tag":"finance"}`)
	if err != nil || len(ownerTagged.(assistantwire.KBListResult).Items) != 0 {
		t.Fatalf("kb.list tag=finance unexpectedly listed sensitive project: err=%v out=%+v", err, ownerTagged)
	}

	// 3. owner-ext CAN read every sensitive entity including 3-step multi-category doc-multi.
	for _, target := range []struct{ kind, id string }{
		{kb.KindProject, "proj-health"},
		{kb.KindPerson, "person-rel"},
		{kb.KindMeeting, "meet-health"},
		{kb.KindChat, "chat-emo"},
		{kb.KindDoc, "doc-multi"},
	} {
		if _, err := callRPC("owner-ext", assistantwire.MethodKBGet, `{"kind":"`+target.kind+`","id":"`+target.id+`"}`); err != nil {
			t.Fatalf("owner-ext kb.get %s/%s: %v", target.kind, target.id, err)
		}
	}
}

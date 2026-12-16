package inboxcontext

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestDraftPublishContextAndDecode(t *testing.T) {
	if pub, txt := DraftPublish(context.Background()); pub || txt != "" {
		t.Fatalf("bare context = (%v, %q), want (false, \"\")", pub, txt)
	}
	ctx := WithDraftPublish(context.Background(), "  I will check after lunch.  ")
	if pub, txt := DraftPublish(ctx); !pub || txt != "I will check after lunch." {
		t.Fatalf("WithDraftPublish = (%v, %q), want (true, trimmed)", pub, txt)
	}

	ins, txt, pub := DecodeDraftRequest(strings.NewReader(`{"instruction":"tell Alex later","text":"  After lunch  ","publish_suggestion":true}`))
	if ins != "tell Alex later" || txt != "After lunch" || !pub {
		t.Fatalf("DecodeDraftRequest = (%q, %q, %v)", ins, txt, pub)
	}

	dctx, gotIns := DraftRequestContext(context.Background(), strings.NewReader(`{"instruction":"later","text":"After lunch","publish_suggestion":true}`))
	if gotIns != "later" {
		t.Fatalf("DraftRequestContext instruction = %q", gotIns)
	}
	if p, fb := DraftPublish(dctx); !p || fb != "After lunch" {
		t.Fatalf("DraftRequestContext publish = (%v, %q)", p, fb)
	}
}

func TestCompleteOrFallbackDraftAndResponseHelpers(t *testing.T) {
	errUnconf := errors.New("unconfigured")
	isUnconf := func(err error) bool { return errors.Is(err, errUnconf) }

	// Direct fallback when no instruction is given and publish_suggestion=true.
	pctx := WithDraftPublish(context.Background(), "Will check by 2pm.")
	got, err := CompleteOrFallbackDraft(pctx, "", false, func() (string, error) {
		t.Fatal("complete should not run when direct fallback applies")
		return "", nil
	}, isUnconf)
	if err != nil || got != "Will check by 2pm." {
		t.Fatalf("direct fallback = (%q, %v)", got, err)
	}

	// Model unconfigured falls back to supplied text when publish_suggestion=true.
	got, err = CompleteOrFallbackDraft(pctx, "tell them 2pm", false, func() (string, error) {
		return "", errUnconf
	}, isUnconf)
	if err != nil || got != "Will check by 2pm." {
		t.Fatalf("unconfigured fallback = (%q, %v)", got, err)
	}

	// WriteDraftSuccess encodes text + optional suggestion_version.
	rec := httptest.NewRecorder()
	WriteDraftSuccess(rec, "Hello", 3)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"suggestion_version":3`) {
		t.Fatalf("WriteDraftSuccess = %d %s", rec.Code, rec.Body.String())
	}

	// AIVisibleFilterConfig fails closed with 503 when config cannot be loaded.
	rec2 := httptest.NewRecorder()
	cfg, prov, ok := AIVisibleFilterConfig(rec2, context.Background(), true, func(context.Context) (*assistantwire.InboxVisibilityConfig, error) {
		return nil, errors.New("db down")
	}, nil, errors.New("inbox unavailable"))
	if ok || cfg != nil || prov != nil || rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("AIVisibleFilterConfig failure = (%v, %v, %v, %d)", cfg, prov, ok, rec2.Code)
	}
}

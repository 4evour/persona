package inboxcontext

import (
	"context"
	"strings"
	"testing"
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
}

package store

import (
	"strings"
	"testing"
)

func TestHookPreviewReferenceOnlyForChildReceipts(t *testing.T) {
	t.Parallel()
	secretBody := "CHILD_SECRET_CONCLUSION_TEXT_MUST_NOT_LEAK_INTO_HOOK_PREVIEW"

	singleMeta := `{"kind":"child_receipt","child_receipt":{"childTaskId":"tsk_c1","childState":"succeeded"}}`
	p1 := formatHookPreviewForMessage("msg_01SINGLE", secretBody, singleMeta, "child_receipt:att_1")
	if strings.Contains(p1, "CHILD_SECRET") || p1 != "child_receipt state=succeeded msg_id=msg_01SINGLE" {
		t.Fatalf("unexpected single child_receipt hook preview: %q", p1)
	}

	barrierMeta := `{"kind":"child_barrier_receipt","child_barrier_receipt":{"barrier_group":"audit","child_results":[{"childTaskId":"tsk_c1"},{"childTaskId":"tsk_c2"}]}}`
	p2 := formatHookPreviewForMessage("msg_02BARRIER", secretBody, barrierMeta, "child_barrier_receipt:tsk_p:audit:abcd")
	if strings.Contains(p2, "CHILD_SECRET") || p2 != "child_barrier_receipt barrier=audit count=2 msg_id=msg_02BARRIER" {
		t.Fatalf("unexpected barrier child_receipt hook preview: %q", p2)
	}

	p3 := formatHookPreviewForMessage("msg_03LEGACY", secretBody, "{}", "child_milestone_silent:att_3")
	if strings.Contains(p3, "CHILD_SECRET") || p3 != "child_receipt state=settled msg_id=msg_03LEGACY" {
		t.Fatalf("unexpected legacy idempotency child_receipt hook preview: %q", p3)
	}

	p4 := formatHookPreviewForMessage("msg_04PEER", "hello peer message", "{}", "")
	if p4 != "hello peer message" {
		t.Fatalf("expected normal peer preview unchanged, got %q", p4)
	}
}

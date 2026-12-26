package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func extractPromptAttachments(triggerPayloadJSON string) []protocol.PromptAttachment {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return nil
	}
	var doc struct {
		Attachments []protocol.PromptAttachment `json:"attachments"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil || len(doc.Attachments) == 0 {
		return nil
	}
	return doc.Attachments
}

func extractPromptAttachmentsFromMap(payload map[string]any) []protocol.PromptAttachment {
	if len(payload) == 0 {
		return nil
	}
	raw, ok := payload["attachments"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []protocol.PromptAttachment:
		if len(v) == 0 {
			return nil
		}
		return append([]protocol.PromptAttachment(nil), v...)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		var out []protocol.PromptAttachment
		if err := json.Unmarshal(b, &out); err != nil || len(out) == 0 {
			return nil
		}
		return out
	}
}

func distinctAttachmentSHAs(attachments []protocol.PromptAttachment) []string {
	if len(attachments) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(attachments))
	out := make([]string, 0, len(attachments))
	for _, att := range attachments {
		sha := strings.ToLower(strings.TrimSpace(att.SHA256))
		if sha == "" {
			continue
		}
		if _, dup := seen[sha]; dup {
			continue
		}
		seen[sha] = struct{}{}
		out = append(out, sha)
	}
	return out
}

func incrementPromptAttachmentBlobRefsTx(ctx context.Context, tx *sql.Tx, payload map[string]any) error {
	shas := distinctAttachmentSHAs(extractPromptAttachmentsFromMap(payload))
	for _, sha := range shas {
		res, err := tx.ExecContext(ctx, `
			UPDATE delivery_blobs SET ref_count = ref_count + 1 WHERE sha256 = ?
		`, sha)
		if err != nil {
			return fmt.Errorf("increment delivery_blobs ref_count for attachment %s: %w", sha, err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: attachment blob %s not found", ErrInvalidInput, sha)
		}
	}
	return nil
}

func decrementPromptAttachmentBlobRefsTx(ctx context.Context, tx *sql.Tx, payload map[string]any) error {
	return decrementAttachmentBlobRefsBySHAsTx(ctx, tx, distinctAttachmentSHAs(extractPromptAttachmentsFromMap(payload)))
}

func decrementAttachmentBlobRefsBySHAsTx(ctx context.Context, tx *sql.Tx, shas []string) error {
	for _, sha := range shas {
		if _, err := tx.ExecContext(ctx, `
			UPDATE delivery_blobs SET ref_count = MAX(0, ref_count - 1) WHERE sha256 = ?
		`, sha); err != nil {
			return fmt.Errorf("decrement delivery_blobs ref_count for attachment %s: %w", sha, err)
		}
	}
	return nil
}

// decrementActivePipelineEdgeRefsTx decrements delivery_blobs.ref_count for all currently active
// kind='pipeline' wakeup_edges matching extraWhere (e.g. "edge_id = ?" or "to_task_id IN (...)").
// Must be called BEFORE updating those edges out of state='active' or deleting them.
func decrementActivePipelineEdgeRefsTx(ctx context.Context, tx *sql.Tx, extraWhere string, args ...any) error {
	query := fmt.Sprintf(`
		SELECT payload_json FROM wakeup_edges
		WHERE kind = 'pipeline' AND state = 'active' AND (%s)
	`, extraWhere)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("query active pipeline edge attachments: %w", err)
	}
	var allSHAs []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		allSHAs = append(allSHAs, distinctAttachmentSHAs(extractPromptAttachments(raw))...)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	return decrementAttachmentBlobRefsBySHAsTx(ctx, tx, allSHAs)
}

func deriveAutoAttachmentTitle(attachments []protocol.PromptAttachment) string {
	if len(attachments) == 0 {
		return "Untitled Task"
	}
	name := strings.TrimSpace(attachments[0].Name)
	if name == "" {
		name = "attachment"
	}
	title := name
	if len(attachments) > 1 {
		title = fmt.Sprintf("%s (+%d)", name, len(attachments)-1)
	}
	if runes := []rune(title); len(runes) > 80 {
		title = string(runes[:80])
	}
	return title
}

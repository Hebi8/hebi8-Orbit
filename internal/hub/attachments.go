package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const maxAttachmentNameRunes = 180

func (s *Server) validatePromptAttachments(ctx context.Context, raw []protocol.PromptAttachment) ([]protocol.PromptAttachment, int, string, error) {
	if len(raw) == 0 {
		return nil, 0, "", nil
	}
	if len(raw) > protocol.MaxPromptAttachments {
		return nil, http.StatusBadRequest, "ERR_TOO_MANY_ATTACHMENTS", fmt.Errorf("at most %d attachments are allowed per message", protocol.MaxPromptAttachments)
	}
	out := make([]protocol.PromptAttachment, 0, len(raw))
	for i, item := range raw {
		sha := strings.TrimSpace(item.SHA256)
		if !sha256Regex.MatchString(sha) {
			return nil, http.StatusBadRequest, "ERR_INVALID_ATTACHMENT", fmt.Errorf("attachments[%d].sha256 must be 64 lowercase hex characters", i)
		}
		rec, err := s.store.GetBlobRecord(ctx, sha)
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusBadRequest, "ERR_ATTACHMENT_NOT_FOUND", fmt.Errorf("attachments[%d] blob %s not found; upload via /api/blobs/{sha256} first", i, sha)
		}
		if err != nil {
			return nil, http.StatusInternalServerError, "ERR_ATTACHMENT_LOOKUP", err
		}
		if rec.SizeBytes < 0 || rec.SizeBytes > protocol.MaxPromptAttachmentBytes {
			return nil, http.StatusBadRequest, "ERR_ATTACHMENT_TOO_LARGE", fmt.Errorf("attachments[%d] exceeds 32 MiB limit (%d bytes)", i, rec.SizeBytes)
		}
		out = append(out, protocol.PromptAttachment{
			SHA256:    sha,
			Name:      protocol.SanitizePromptAttachmentName(item.Name, "attachment", maxAttachmentNameRunes),
			MimeType:  protocol.NormalizePromptAttachmentMime(item.MimeType),
			SizeBytes: rec.SizeBytes,
		})
	}
	return out, 0, "", nil
}

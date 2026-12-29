package runner

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
)

const (
	maxInlineACPImageBytes = 20 << 20 // 20 MiB
	maxInlineACPAudioBytes = 20 << 20 // 20 MiB
	maxStagedNameRunes     = 120
)

var runnerSHA256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
var leadingTurnPresenceRe = regexp.MustCompile(`(?s)^\s*<turn_presence\b[^>]*>.*?</turn_presence>\s*`)

type stagedPromptAttachment struct {
	Attachment     protocol.PromptAttachment
	LocalPath      string
	NormalizedMime string
	SizeBytes      int64
	InlineData     []byte
}

func isInlineACPImageMime(mimeType string) bool {
	switch protocol.NormalizePromptAttachmentMime(mimeType) {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return true
	default:
		return false
	}
}

func isInlineACPAudioMime(mimeType string) bool {
	switch protocol.NormalizePromptAttachmentMime(mimeType) {
	case "audio/wav", "audio/wave", "audio/x-wav",
		"audio/mpeg", "audio/mp3",
		"audio/mp4", "audio/x-m4a",
		"audio/aac", "audio/ogg", "audio/opus", "audio/webm", "audio/flac":
		return true
	default:
		return false
	}
}

func canonicalACPAudioMime(mimeType string) string {
	norm := protocol.NormalizePromptAttachmentMime(mimeType)
	switch norm {
	case "audio/wave", "audio/x-wav":
		return "audio/wav"
	default:
		return norm
	}
}

func isPathWithinDir(target, dir string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	absTarget, err1 := filepath.Abs(target)
	absDir, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absTarget)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "..")
}

func removeStagedAttachmentsDir(stageDir string) {
	if strings.TrimSpace(stageDir) == "" {
		return
	}
	_ = filepath.Walk(stageDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
	_ = os.RemoveAll(stageDir)
}

func (r *Runner) stageAttemptAttachments(
	ctx context.Context,
	attemptID string,
	worktreePath string,
	attachments []protocol.PromptAttachment,
) (string, []stagedPromptAttachment, error) {
	if len(attachments) == 0 {
		return "", nil, nil
	}
	hubHTTP := strings.TrimRight(strings.TrimSpace(r.currentHubHTTPURL()), "/")
	if hubHTTP == "" {
		return "", nil, errors.New("runner HubHTTPURL not configured; cannot fetch prompt attachments")
	}
	safeAttemptID := protocol.SanitizePromptAttachmentName(attemptID, "attempt", maxStagedNameRunes)
	stageDir := filepath.Join(r.cfg.DataDir, "runtime", "attachments", safeAttemptID)
	absStageDir, err := filepath.Abs(stageDir)
	if err != nil {
		return "", nil, fmt.Errorf("resolve attachment staging dir: %w", err)
	}
	if isPathWithinDir(absStageDir, worktreePath) {
		return "", nil, fmt.Errorf("refusing to stage attachments inside worktree %q", worktreePath)
	}
	if err := os.MkdirAll(absStageDir, 0o755); err != nil {
		return "", nil, fmt.Errorf("create attachment staging dir: %w", err)
	}

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			removeStagedAttachmentsDir(absStageDir)
		}
	}()

	staged := make([]stagedPromptAttachment, 0, len(attachments))
	for i, att := range attachments {
		sha := strings.ToLower(strings.TrimSpace(att.SHA256))
		if !runnerSHA256HexRe.MatchString(sha) {
			return "", nil, fmt.Errorf("attachment[%d] has invalid sha256 %q", i, att.SHA256)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubHTTP+"/api/blobs/"+sha, nil)
		if err != nil {
			return "", nil, fmt.Errorf("build attachment fetch request %s: %w", sha, err)
		}
		r.setRunnerHTTPAuthHeaders(req)
		resp, err := r.httpClient.Do(req)
		if err != nil {
			return "", nil, fmt.Errorf("fetch attachment blob %s: %w", sha, err)
		}
		if resp.StatusCode != http.StatusOK {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return "", nil, fmt.Errorf("fetch attachment blob %s returned HTTP %d: %s", sha, resp.StatusCode, strings.TrimSpace(string(snippet)))
		}

		safeName := protocol.SanitizePromptAttachmentName(att.Name, "attachment", maxStagedNameRunes)
		destPath := filepath.Join(absStageDir, fmt.Sprintf("%d-%s", i+1, safeName))
		tmpPath := filepath.Join(absStageDir, fmt.Sprintf(".tmp-%d-%s", i+1, sha[:12]))
		f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			_ = resp.Body.Close()
			return "", nil, fmt.Errorf("create staged attachment file %s: %w", destPath, err)
		}

		normMime := protocol.NormalizePromptAttachmentMime(att.MimeType)
		hasher := sha256.New()
		writers := []io.Writer{f, hasher}
		var memCap *limitedBuffer
		switch {
		case isInlineACPImageMime(normMime):
			memCap = &limitedBuffer{max: maxInlineACPImageBytes}
			writers = append(writers, memCap)
		case isInlineACPAudioMime(normMime):
			memCap = &limitedBuffer{max: maxInlineACPAudioBytes}
			writers = append(writers, memCap)
		}

		n, copyErr := io.Copy(io.MultiWriter(writers...), io.LimitReader(resp.Body, protocol.MaxPromptAttachmentBytes+1))
		_ = resp.Body.Close()
		closeErr := f.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(tmpPath)
			if copyErr != nil {
				return "", nil, fmt.Errorf("read attachment blob %s: %w", sha, copyErr)
			}
			return "", nil, fmt.Errorf("close staged attachment %s: %w", destPath, closeErr)
		}
		if n > protocol.MaxPromptAttachmentBytes {
			_ = os.Remove(tmpPath)
			return "", nil, fmt.Errorf("attachment blob %s exceeds 32 MiB limit", sha)
		}
		if actualSHA := hex.EncodeToString(hasher.Sum(nil)); actualSHA != sha {
			_ = os.Remove(tmpPath)
			return "", nil, fmt.Errorf("attachment blob %s sha256 mismatch (got %s)", sha, actualSHA)
		}
		if err := os.Chmod(tmpPath, 0o444); err != nil {
			_ = os.Remove(tmpPath)
			return "", nil, fmt.Errorf("chmod read-only staged attachment %s: %w", destPath, err)
		}
		if err := os.Rename(tmpPath, destPath); err != nil {
			_ = os.Remove(tmpPath)
			return "", nil, fmt.Errorf("finalize staged attachment %s: %w", destPath, err)
		}
		var inlineBuf []byte
		if memCap != nil && !memCap.exceeded {
			inlineBuf = memCap.buf
		}
		staged = append(staged, stagedPromptAttachment{
			Attachment:     att,
			LocalPath:      destPath,
			NormalizedMime: normMime,
			SizeBytes:      n,
			InlineData:     inlineBuf,
		})
	}

	cleanupOnErr = false
	return absStageDir, staged, nil
}

type limitedBuffer struct {
	max      int
	buf      []byte
	exceeded bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if !b.exceeded {
		if len(b.buf)+len(p) > b.max {
			b.exceeded = true
			b.buf = nil
		} else {
			b.buf = append(b.buf, p...)
		}
	}
	return len(p), nil
}

func buildAttachmentPromptBlocks(promptText string, staged []stagedPromptAttachment, supportsImage bool, supportsAudio bool) []acp.ContentBlock {
	if len(staged) == 0 {
		return []acp.ContentBlock{acp.TextBlock(promptText)}
	}
	var manifest strings.Builder
	manifest.WriteString("<attached_media>\n")
	mediaBlocks := make([]acp.ContentBlock, 0, len(staged))
	for i, item := range staged {
		name := protocol.SanitizePromptAttachmentName(item.Attachment.Name, "attachment", maxStagedNameRunes)
		if strings.HasPrefix(item.NormalizedMime, "audio/") {
			includeAudio := supportsAudio && len(item.InlineData) > 0 && isInlineACPAudioMime(item.NormalizedMime)
			inlineTag := "no"
			if includeAudio {
				inlineTag = "yes"
				mediaBlocks = append(mediaBlocks, acp.AudioBlock(
					base64.StdEncoding.EncodeToString(item.InlineData),
					canonicalACPAudioMime(item.NormalizedMime),
				))
			}
			fmt.Fprintf(&manifest, "- [%d] %s (%s, %d bytes, inline_audio=%s): %s\n",
				i+1, name, item.NormalizedMime, item.SizeBytes, inlineTag, item.LocalPath)
			continue
		}
		includeInline := supportsImage && len(item.InlineData) > 0 && isInlineACPImageMime(item.NormalizedMime)
		inlineTag := "no"
		if includeInline {
			inlineTag = "yes"
			mediaBlocks = append(mediaBlocks, acp.ImageBlock(
				base64.StdEncoding.EncodeToString(item.InlineData),
				item.NormalizedMime,
			))
		}
		fmt.Fprintf(&manifest, "- [%d] %s (%s, %d bytes, inline_image=%s): %s\n",
			i+1, name, item.NormalizedMime, item.SizeBytes, inlineTag, item.LocalPath)
	}
	manifest.WriteString("</attached_media>")

	trimmed := strings.TrimSpace(promptText)
	prefix, trailing, hasTrailing := splitTrailingTurnPresence(promptText)
	userCheck := trimmed
	if hasTrailing {
		userCheck = strings.TrimSpace(prefix)
	}
	userPortion := strings.TrimSpace(leadingTurnPresenceRe.ReplaceAllString(userCheck, ""))

	var finalText string
	switch {
	case trimmed == "":
		finalText = "Please inspect the attached media/files.\n\n" + manifest.String()
	case hasTrailing && userPortion == "":
		if strings.TrimSpace(prefix) == "" {
			finalText = "Please inspect the attached media/files.\n\n" + manifest.String() + "\n\n" + trailing
		} else {
			finalText = strings.TrimRight(prefix, "\n") + "\n\nPlease inspect the attached media/files.\n\n" + manifest.String() + "\n\n" + trailing
		}
	case hasTrailing:
		finalText = strings.TrimRight(prefix, "\n") + "\n\n" + manifest.String() + "\n\n" + trailing
	case userPortion == "":
		finalText = trimmed + "\n\nPlease inspect the attached media/files.\n\n" + manifest.String()
	default:
		finalText = strings.TrimRight(promptText, "\n") + "\n\n" + manifest.String()
	}

	blocks := make([]acp.ContentBlock, 0, 1+len(mediaBlocks))
	blocks = append(blocks, acp.TextBlock(finalText))
	blocks = append(blocks, mediaBlocks...)
	return blocks
}

// splitTrailingTurnPresence detects a trailing <turn_presence mode="...">...</turn_presence> block
// without matching across earlier <turn_presence> blocks in the prompt.
func splitTrailingTurnPresence(s string) (prefix, trailing string, ok bool) {
	start, end, ok := protocol.FindTrailingTurnPresenceBounds(s)
	if !ok {
		return s, "", false
	}
	trailing = s[start:end]
	prefix = strings.TrimRight(s[:start], " \t\r\n")
	return prefix, trailing, true
}

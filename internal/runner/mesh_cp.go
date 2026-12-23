package runner

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/meshcp"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func optionBool(opts map[string]any, key string) bool {
	if opts == nil {
		return false
	}
	v, ok := opts[key]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

func (r *Runner) handleMeshCPPush(ctx context.Context, mc *protocol.MeshConn, spec protocol.MeshDialSpec) error {
	rawDest := strings.TrimSpace(spec.Path)
	if rawDest == "" {
		return mc.WriteExit(1, "cp_push requires non-empty path")
	}
	destEndsSlash := strings.HasSuffix(rawDest, "/") || strings.HasSuffix(rawDest, "\\")
	destPath := expandMeshPath(rawDest)

	opts := meshcp.ExtractOptions{
		DestEndsSlash:  destEndsSlash,
		SingleFileHint: optionBool(spec.Options, "singleFile"),
		ExpectDir:      optionBool(spec.Options, "expectDir"),
	}

	pr, pw := io.Pipe()
	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()

	readErrCh := make(chan error, 1)
	go func() {
		var rerr error
	readLoop:
		for {
			if readCtx.Err() != nil {
				rerr = readCtx.Err()
				break readLoop
			}
			frame, err := mc.ReadFrame()
			if err != nil {
				if errors.Is(err, io.EOF) {
					rerr = errors.New("cp_push stream closed before EOF marker")
				} else {
					rerr = err
				}
				break readLoop
			}
			switch frame.Channel {
			case protocol.MeshChanData:
				if len(frame.Payload) > 0 {
					if _, werr := pw.Write(frame.Payload); werr != nil {
						rerr = werr
						break readLoop
					}
				}
			case protocol.MeshChanEOF:
				_ = pw.Close()
				readErrCh <- nil
				return
			}
		}
		_ = pw.CloseWithError(rerr)
		readErrCh <- rerr
	}()

	extractErr := meshcp.Extract(pr, destPath, opts)
	if extractErr != nil {
		cancelRead()
		_ = pr.CloseWithError(extractErr)
		_ = mc.WriteExit(1, extractErr.Error())
		_ = mc.Close()
		<-readErrCh
		return nil
	}
	_ = pr.Close()
	if rerr := <-readErrCh; rerr != nil {
		return mc.WriteExit(1, rerr.Error())
	}
	return mc.WriteExit(0, "")
}

func (r *Runner) handleMeshCPPull(ctx context.Context, mc *protocol.MeshConn, spec protocol.MeshDialSpec) error {
	rawSrc := strings.TrimSpace(spec.Path)
	if rawSrc == "" {
		return mc.WriteExit(1, "cp_pull requires non-empty path")
	}
	srcPath := expandMeshPath(rawSrc)
	if _, err := os.Lstat(srcPath); err != nil {
		return mc.WriteExit(1, err.Error())
	}

	tw := tar.NewWriter(mc.DataWriter(protocol.MeshChanData))
	writeErr := meshcp.WritePaths(ctx, tw, []string{srcPath})
	closeErr := tw.Close()
	if writeErr != nil {
		return mc.WriteExit(1, writeErr.Error())
	}
	if closeErr != nil {
		return mc.WriteExit(1, closeErr.Error())
	}
	if err := mc.WriteEOF(); err != nil {
		return err
	}
	return mc.WriteExit(0, "")
}

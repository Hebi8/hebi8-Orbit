//go:build !unix

package runner

import "os"

func fileSystemIdentity(_ os.FileInfo) string {
	return ""
}

//go:build !unix

package api

import "os"

// fileLinkCount is unknown where the platform does not report links.
func fileLinkCount(os.FileInfo) (uint64, bool) { return 0, false }

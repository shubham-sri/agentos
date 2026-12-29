//go:build !linux

package pipe

import "io/fs"

// Only the pipe container, which is Linux, looks at workspaces.
func changed(fs.FileInfo) int64 { return 0 }

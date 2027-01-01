package sharedtmp

import "os"

// The Windows temp directory already belongs to one user.
func ownedOnlyByMe(os.FileInfo) bool { return true }

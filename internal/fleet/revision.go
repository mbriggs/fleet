package fleet

import (
	"crypto/sha256"
	"encoding/hex"
)

// Revision identifies the exact content of an editable file. It is empty for a file that doesn't exist.
type Revision string

func RevisionOf(content string) Revision {
	sum := sha256.Sum256([]byte(content))
	return Revision(hex.EncodeToString(sum[:]))
}

// CheckRevision refuses a save that was based on different content than now, the revision of what
// is there. Call it under the lock that guards the write.
//
// Agents also edit memory files directly on disk, without that lock. A change that lands
// between this check and the write can still be lost.
func CheckRevision(expected, now Revision) error {
	if expected != now {
		return Conflict("the file changed since it was opened, so nothing was saved")
	}
	return nil
}

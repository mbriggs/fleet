//go:build !darwin

package daemon

func processStartEpochSecs(_ int32) *int64 {
	return nil
}

func ReapOrphanedPGID(_ int32, _ *int64) {}

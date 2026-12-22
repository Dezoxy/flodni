package warmup

func (d *DiskWarmupCache) hasVerifiedSource() bool {
	if d.verifyBlocks {
		return d.readSizedVerified != nil
	}
	return ReadVerified != nil
}

// A shorter claimed file can fit entirely inside a verified resident file.
// Only the size-aware copy can bind those bytes to the checked geometry.
// On failure the caller discards the whole destination, including any prefix.
func (d *DiskWarmupCache) copyVerified(hash string, fileID int, size, off int64, dst []byte) bool {
	if d.verifyBlocks {
		return d.readSizedVerified != nil && size > 0 && off >= 0 && len(dst) > 0 &&
			off <= size-int64(len(dst)) && d.readSizedVerified(hash, fileID, size, off, dst)
	}
	return ReadVerified != nil && ReadVerified(hash, fileID, off, dst)
}

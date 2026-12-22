package warmup

// Only immutable coordinates cross the foreground boundary in checked
// mode. Never retain the caller's bytes or wait for space in the queue.
func (d *DiskWarmupCache) queueCheckedWrite(w warmupWrite) {
	if RangeVerified == nil || d.readSizedVerified == nil || w.len <= 0 || w.off < 0 || w.size <= 0 || w.off > w.size-int64(w.len) || w.gen != d.writeGeneration() {
		return
	}
	select {
	case d.writeCh <- w:
	default:
		if !w.tail {
			writeQueueDrops.Add(1)
		}
	}
}

// Only the disk worker copies resident data. The bounded verification
// waiters retain coordinates only and re-enter through the same admission.
func (d *DiskWarmupCache) processCheckedWrite(w warmupWrite) {
	if w.gen != d.writeGeneration() {
		return
	}
	if !w.ready && !RangeVerified(w.hash, w.fileID, w.off, int64(w.len)) {
		w.ready = true
		d.awaitVerification(w.hash, w.fileID, w.off, int64(w.len), w.gen, w.tail, func() { d.queueCheckedWrite(w) })
		return
	}
	if w.gen != d.writeGeneration() {
		return
	}
	p := borrowWriteBuffer(w.len)
	defer releaseWriteBuffer(p)
	data := (*p)[:w.len]
	if !d.copyVerified(w.hash, w.fileID, w.size, w.off, data) {
		return
	}
	if !w.tail {
		d.processSizedWrite(w.hash, w.fileID, data, w.off, w.size, w.gen)
	} else if d.writeTailAtGeneration(w.hash, w.fileID, data, w.off, w.size, w.gen) {
		d.noteWrite(w.hash, w.fileID)
	}
}

func borrowWriteBuffer(n int) *[]byte {
	bufPtr := warmupWritePool.Get().(*[]byte)
	if len(*bufPtr) < n {
		warmupWritePool.Put(bufPtr)
		buf := make([]byte, n)
		bufPtr = &buf
	}
	writeBufferBytes.Add(int64(cap(*bufPtr)))
	return bufPtr
}

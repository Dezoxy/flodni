package torr

// FileSpan is the share of a torrent-wide byte range that falls in one file (Dezoxy fork):
// [Lo, Hi) relative to the file, and the file's size. FileID is the 1-based id Status()
// gives the file, the one every other part of the daemon names a file by.
type FileSpan struct {
	FileID       int
	Lo, Hi, Size int64
}

// fileExtent is a file's place in the torrent: its id, where it starts, how long it is.
type fileExtent struct {
	id             int
	offset, length int64
}

// spansOf maps [off, off+n) of the torrent onto the files it touches, in file order. Files
// with no bytes in the range, and empty files, give nothing; a range past the end of the
// files is clipped to them.
func spansOf(files []fileExtent, off, n int64) []FileSpan {
	if n <= 0 || off < 0 {
		return nil
	}
	end := off + n
	var out []FileSpan
	for _, f := range files {
		if f.length <= 0 {
			continue
		}
		lo, hi := max(off, f.offset), min(end, f.offset+f.length)
		if lo >= hi {
			continue
		}
		out = append(out, FileSpan{FileID: f.id, Lo: lo - f.offset, Hi: hi - f.offset, Size: f.length})
	}
	return out
}

// FileSpans maps a torrent-wide byte range, such as one piece, onto the files it covers,
// numbered as RangeVerified numbers them: ids from Status(), matched to the engine's files by
// path, on one snapshot of the torrent. A torrent that is missing, closed or has no info
// gives nothing.
func (t *Torrent) FileSpans(off, n int64) []FileSpan {
	if t == nil {
		return nil
	}
	tt := t.Torrent // drop() may nil the field; use one snapshot throughout
	if tt == nil || tt.Info() == nil {
		return nil
	}
	ids := map[string]int{}
	for _, fs := range t.Status().FileStats {
		if fs != nil {
			ids[fs.Path] = fs.Id
		}
	}
	var files []fileExtent
	for _, tf := range tt.Files() {
		if id, ok := ids[tf.Path()]; ok {
			files = append(files, fileExtent{id: id, offset: tf.Offset(), length: tf.Length()})
		}
	}
	return spansOf(files, off, n)
}

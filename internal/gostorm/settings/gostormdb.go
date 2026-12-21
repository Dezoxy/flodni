package settings

import "errors"

type GoStormDB interface {
	CloseDB()
	Get(xPath, name string) []byte
	Set(xPath, name string, value []byte)
	List(xPath string) []string
	Rem(xPath, name string)
	Clear(xPath string)
}

var (
	ErrStoreUnavailable = errors.New("torrent store unavailable")
	ErrInvalidRecord    = errors.New("invalid stored torrent record")
)

// recordReader distinguishes a missing key (nil, nil) from a failed read.
// A positive limit rejects oversize records before copying them out of storage.
type recordReader interface {
	getRecord(xPath, name string, maxBytes int) ([]byte, error)
}

func readRecord(db GoStormDB, path, key string, maxBytes int) ([]byte, error) {
	if reader, ok := db.(recordReader); ok {
		return reader.getRecord(path, key, maxBytes)
	}
	return nil, ErrStoreUnavailable
}

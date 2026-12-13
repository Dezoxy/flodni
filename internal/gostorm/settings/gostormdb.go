package settings

type GoStormDB interface {
	CloseDB()
	Get(xPath, name string) []byte
	Set(xPath, name string, value []byte)
	List(xPath string) []string
	Rem(xPath, name string)
	Clear(xPath string)
}

// boundedReader can reject an oversize value before copying it out of storage.
type boundedReader interface {
	getBounded(xPath, name string, maxBytes int) []byte
}

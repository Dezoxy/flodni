package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"flodni/internal/gostorm/torr"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/web/api/utils"
)

// playGet is a seam for the tests.
var playGet = func(hash string) (*torr.Torrent, error) { return torr.LookupPlayback(hash, true) }

func abortPlayback(c *gin.Context, err error) {
	switch {
	case errors.Is(err, torr.ErrNotStored):
		c.AbortWithError(http.StatusNotFound, err)
	case errors.Is(err, torr.ErrEngineNotReady), errors.Is(err, torr.ErrStoreUnavailable):
		c.AbortWithError(http.StatusServiceUnavailable, err)
	default:
		c.AbortWithError(http.StatusInternalServerError, err)
	}
}

// play godoc
//
//	@Summary		Play given torrent by infohash
//	@Description	Play given torrent referenced by infohash and file id.
//
//	@Tags			API
//
//	@Param			hash		path	string	true	"Torrent infohash"
//	@Param			id			path	string	true	"File index in torrent"
//
//	@Produce		application/octet-stream
//	@Success		200	"Torrent data"
//	@Router			/play/{hash}/{id} [get]
func play(c *gin.Context) {
	hash := c.Param("hash")
	indexStr := c.Param("id")
	notAuth := c.GetBool("auth_required") && c.GetString(gin.AuthUserKey) == ""

	if hash == "" || indexStr == "" {
		c.AbortWithError(http.StatusNotFound, errors.New("no infohash or file index in link"))
		return
	}

	// A bare hash (40 hex or 32 base32) is the only input: never a magnet, a token, a
	// URL or a path, and never fetched or read (this GET is open to any web page
	// when no token is set).
	infoHash, ok := utils.StrictHash(hash)
	if !ok {
		c.AbortWithError(http.StatusBadRequest, errors.New("not an info hash"))
		return
	}

	tor, err := playGet(infoHash)
	if tor == nil && notAuth {
		c.Header("WWW-Authenticate", "Basic realm=Authorization Required")
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}

	if err != nil {
		abortPlayback(c, err)
		return
	}
	if tor == nil {
		c.AbortWithError(http.StatusNotFound, errors.New("error get torrent"))
		return
	}

	if tor.Stat == state.TorrentInDB {
		// A wake of a stored torrent: from its record only, never from the link.
		tor, err = loadStored(c.Request.Context(), infoHash)
		if err != nil {
			abortPlayback(c, err)
			return
		}
	}

	if !tor.GotInfo() {
		c.AbortWithError(http.StatusInternalServerError, errors.New("torrent connection timeout"))
		return
	}

	// find file
	index := -1
	if len(tor.Files()) == 1 {
		index = 1
	} else {
		ind, err := strconv.Atoi(indexStr)
		if err == nil {
			index = ind
		}
	}
	if index == -1 { // if file index not set and play file exec
		c.AbortWithError(http.StatusBadRequest, errors.New("file \"index\" is wrong"))
		return
	}

	streamOrFail(c, tor, index)
}

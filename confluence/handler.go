package confluence

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/log"
	"github.com/anacrolix/missinggo/v2/refclose"
	"github.com/anacrolix/squirrel"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

type Handler struct {
	Logger         *log.Logger
	TC             *torrent.Client
	TorrentGrace   time.Duration
	OnTorrentGrace func(t *torrent.Torrent)

	// Caching metainfos is worthwhile for Confluence because it provides a cache eviction
	// implemention by default. The torrent Client handles caching pieces, but doesn't cache the
	// infos. If the metainfo isn't provided each time a torrent is evicted, each new access of
	// torrent will have to wait to get the info again to be useful.

	// If non-nil, this is the directory to cache metainfos in.
	MetainfoCacheDir *string
	// A squirrel Cache to storage the metainfos. Supercedes the MetainfoCacheDir.
	MetainfoStorage *squirrel.Cache
	// Bring your own metainfo storage. Supercedes all alternatives.
	MetainfoStorageInterface MetainfoStorage

	// Called as soon as a new torrent is added, with the cached metainfo if it's found.
	OnNewTorrent func(newTorrent *torrent.Torrent, cachedMetainfo *metainfo.MetaInfo)
	DhtServers   []*dht.Server
	Storage      *storage.Client
	// Alter metainfos returned from upload handler. For example to add trackers, nodes, comments etc.
	ModifyUploadMetainfo func(mi *metainfo.MetaInfo)

	// Uploads tracks the lifecycle of upload sessions keyed by info-hash. It
	// is lazily initialized; embedders and tests may supply their own manager.
	Uploads *UploadManager
	// UploadHooks provides optional observability and fault-injection points
	// for upload sessions. The zero value is ready to use; install hooks
	// before serving requests.
	UploadHooks UploadHookSet
	// RemoveUploadArtifacts, if non-nil, is invoked when an upload session
	// fails after its pieces have been published into the canonical piece
	// storage (commit-phase failure). It must remove the canonical piece data
	// for the info-hash. The private staging area is always removed and the
	// metainfo is removed independently via the configured metainfo storage.
	RemoveUploadArtifacts func(ctx context.Context, ih metainfo.Hash) error

	mux         http.ServeMux
	initOnce    sync.Once
	uploadsOnce sync.Once
	hooksMu     sync.RWMutex
	torrentRefs refclose.RefPool
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.init()
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) metainfoCacheDir() string {
	if h.MetainfoCacheDir == nil {
		return "torrents"
	}
	return *h.MetainfoCacheDir
}

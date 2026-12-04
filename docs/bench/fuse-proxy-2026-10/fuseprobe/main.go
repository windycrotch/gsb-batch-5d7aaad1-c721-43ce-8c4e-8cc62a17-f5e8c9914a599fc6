// fuseprobe: benchmark-only loopback FUSE filesystem used for the GHA-001
// spike (docs/bench/fuse-proxy-2026-10). NOT part of gha-scaleset.
//
// It serves -src at -mnt with allow_other, nosuid, nodev and
// default_permissions, and shifts uids/gids by -shift so that Sysbox runners
// (container uid 0 = host uid <shift>) see their files with the right owner
// while the backing directory keeps container ids (1001:1001), like today's
// ID-mapped mounts.
//
// Build: CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o fuseprobe .
// Run:   sudo ./fuseprobe -src /srv/x/backing -mnt /srv/x/mnt -shift 165536 [-keep-cache]
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

var (
	shift     uint32
	keepCache bool
)

type node struct{ fs.LoopbackNode }

func toDisk(id uint32) uint32 {
	if shift != 0 && id >= shift {
		return id - shift
	}
	return id
}

func toHost(id uint32) uint32 { return id + shift }

func fix(a *fuse.Attr) { a.Uid, a.Gid = toHost(a.Uid), toHost(a.Gid) }

func (n *node) rel() string { return n.Path(n.Root()) }

// own stores the caller's container ids on disk and reports the caller's
// host ids back to the kernel.
func (n *node) own(ctx context.Context, name string, a *fuse.Attr) {
	if c, ok := fuse.FromContext(ctx); ok {
		_ = syscall.Lchown(filepath.Join(n.RootData.Path, n.rel(), name), int(toDisk(c.Uid)), int(toDisk(c.Gid)))
		a.Uid, a.Gid = c.Uid, c.Gid
	}
}

func (n *node) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	e := n.LoopbackNode.Getattr(ctx, f, out)
	fix(&out.Attr)
	return e
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	i, e := n.LoopbackNode.Lookup(ctx, name, out)
	fix(&out.Attr)
	return i, e
}

func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	fh, ff, e := n.LoopbackNode.Open(ctx, flags)
	if keepCache {
		ff |= fuse.FOPEN_KEEP_CACHE
	}
	return fh, ff, e
}

func (n *node) Create(ctx context.Context, name string, fl, m uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	i, fh, ff, e := n.LoopbackNode.Create(ctx, name, fl, m, out)
	if e == 0 {
		n.own(ctx, name, &out.Attr)
		if keepCache {
			ff |= fuse.FOPEN_KEEP_CACHE
		}
	}
	return i, fh, ff, e
}

func (n *node) Mkdir(ctx context.Context, name string, m uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	i, e := n.LoopbackNode.Mkdir(ctx, name, m, out)
	if e == 0 {
		n.own(ctx, name, &out.Attr)
	}
	return i, e
}

func (n *node) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	i, e := n.LoopbackNode.Symlink(ctx, target, name, out)
	if e == 0 {
		n.own(ctx, name, &out.Attr)
	}
	return i, e
}

func (n *node) Setattr(ctx context.Context, f fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if u, ok := in.GetUID(); ok {
		in.Uid = toDisk(u)
	}
	if g, ok := in.GetGID(); ok {
		in.Gid = toDisk(g)
	}
	e := n.LoopbackNode.Setattr(ctx, f, in, out)
	fix(&out.Attr)
	return e
}

func main() {
	src := flag.String("src", "", "backing directory")
	mnt := flag.String("mnt", "", "mount point")
	sh := flag.Uint("shift", 0, "uid/gid shift (Sysbox CE: first id of the sysbox range in /etc/subuid); 0 = none")
	flag.BoolVar(&keepCache, "keep-cache", false, "FOPEN_KEEP_CACHE: keep page cache between opens")
	timeout := flag.Duration("attr-timeout", time.Second, "attr/entry cache timeout")
	flag.Parse()
	shift = uint32(*sh)
	var st syscall.Stat_t
	if err := syscall.Stat(*src, &st); err != nil {
		log.Fatal(err)
	}
	root := &fs.LoopbackRoot{Path: *src, Dev: uint64(st.Dev)}
	root.NewNode = func(r *fs.LoopbackRoot, _ *fs.Inode, _ string, _ *syscall.Stat_t) fs.InodeEmbedder {
		return &node{fs.LoopbackNode{RootData: r}}
	}
	rn := &node{fs.LoopbackNode{RootData: root}}
	root.RootNode = rn
	srv, err := fs.Mount(*mnt, rn, &fs.Options{
		AttrTimeout: timeout, EntryTimeout: timeout,
		MountOptions: fuse.MountOptions{
			AllowOther: true, FsName: "gha-volproxy", Name: "ghavp", MaxWrite: 1 << 20,
			Options: []string{"nosuid", "nodev", "default_permissions"},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("mounted %s -> %s shift=%d keep-cache=%v attr-timeout=%s", *src, *mnt, shift, keepCache, *timeout)
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-c; _ = srv.Unmount() }()
	srv.Wait()
}

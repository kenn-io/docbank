package corestore

import (
	"container/list"
	"sync"

	"golang.org/x/sync/singleflight"
)

type PhotoSearchMemo struct {
	Mu       sync.Mutex
	Entries  map[[32]byte]*list.Element
	Lru      list.List
	Bytes    int
	Revision uint64
	// flight shares one run of a match among the requests that need it at once.
	Flight singleflight.Group
}

type PhotoSearchTestHooks struct {
	Budget                                                       *int
	BeforeLexicalReadHook, AfterLexicalPinHook, BeforeCommitHook func()
}

func (s *Core) hasPhotoSearchEntries() bool {
	s.PhotoSearchMemo.Mu.Lock()
	defer s.PhotoSearchMemo.Mu.Unlock()
	return len(s.PhotoSearchMemo.Entries) != 0
}

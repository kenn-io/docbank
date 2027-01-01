package photostore

// SubscribePhotoEvents delivers one signal per committed change to data Photos reads, until the caller unsubscribes or the store closes.
// Signals that go unread merge into one.
func (s *Photos) SubscribePhotoEvents() (<-chan struct{}, func()) {
	f := &s.PhotoEvents
	f.Lock()
	defer f.Unlock()
	ch := make(chan struct{}, 1)
	if f.Closed {
		close(ch)
		return ch, func() {}
	}
	if f.Subscribers == nil {
		f.Subscribers = make(map[chan struct{}]struct{})
	}
	f.Subscribers[ch] = struct{}{}
	return ch, func() {
		f.Lock()
		defer f.Unlock()
		if _, ok := f.Subscribers[ch]; ok {
			delete(f.Subscribers, ch)
			close(ch)
		}
	}
}

func (s *Photos) ClosePhotoEvents() {
	f := &s.PhotoEvents
	f.Lock()
	defer f.Unlock()
	f.Closed = true
	for ch := range f.Subscribers {
		close(ch)
		delete(f.Subscribers, ch)
	}
}

package guest

import "time"

// pingEvery is how often a terminal or an exec writes something to its client
// even with nothing to say. A connection can die without a word (a
// fork on gVisor does that to its source's), which only a write finds out: a
// quiet command would keep the sandbox awake.
const pingEvery = 20 * time.Second

// keepPinging calls ping every s.pingEvery, one at a time, until one fails or
// stop is called, which waits for the last one. A ping isn't activity, and has
// no deadline: a client that reads slowly can't be told from one that is gone.
func (s *Server) keepPinging(ping func() error) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(s.pingEvery)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
			}
			if ping() != nil {
				return
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

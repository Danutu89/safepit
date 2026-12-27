package node

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// Several hibernations may be recorded at once, the first ones on the node too:
// they all get the one key that the first made.
func TestFirstRecordsAtOnceShareTheKey(t *testing.T) {
	for range 20 {
		s := newHibernateStore(t.TempDir())
		if _, _, err := s.open(); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = s.save(fmt.Sprintf("sb%d", i), &hibernateRecord{Manifest: &snapshot.Manifest{}})
			}()
		}
		wg.Wait()
		s.close()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
}

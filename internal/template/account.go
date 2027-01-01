package template

import (
	"fmt"
	"sync"
	"time"
)

// Account is what the texts of several rules may use together: those of a namespace of Kubernetes, whose
// authors must not stop the rules of the others.
type Account struct {
	mu sync.Mutex
	// kept is how many bytes their alerts keep.
	kept int
	// left is the time that the texts may take, at the time of the last look.
	left time.Duration
	at   time.Time
}

const (
	// maxKept is far more than thousands of alerts need, with their descriptions.
	maxKept = 100 << 20
	// KeptText is what a text takes besides its characters.
	KeptText = 200
	// maxLeft is the time that the texts may take at once, and a part of each second comes back.
	maxLeft  = 10 * time.Second
	timePart = 4
)

var errTime = &QueryError{fmt.Errorf("the texts of this namespace take too long together, they may use 1/%d of a processor", timePart)}

// NewAccount returns an account where nothing is used.
func NewAccount() *Account { return &Account{left: maxLeft, at: time.Now()} }

// Follow takes the time that the previous version of the account has left.
func (a *Account) Follow(old *Account) {
	old.mu.Lock()
	left, at := old.left, old.at
	old.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.left, a.at = left, at
}

// Full tells whether the account has all its time.
func (a *Account) Full() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refill()
	return a.left >= maxLeft
}

func (a *Account) refill() {
	now := time.Now()
	a.left, a.at = min(maxLeft, a.left+max(0, now.Sub(a.at))/timePart), now
}

// spend takes some time, and returns an error if there is none.
func (a *Account) spend(spent time.Duration) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refill()
	a.left = max(a.left-spent, -maxLeft)
	if a.left <= 0 {
		return errTime
	}
	return nil
}

// Keep counts what an alert keeps, and returns an error if there is too much. Without an error or with
// one, Release must be called once the alert is gone.
func (a *Account) Keep(size int) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.kept += size; a.kept > maxKept {
		return fmt.Errorf("the alerts of this namespace have too many texts, %d MB at most", maxKept>>20)
	}
	return nil
}

// Release is the end of what Keep counted.
func (a *Account) Release(size int) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kept -= size
}

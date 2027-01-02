package template

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

// Account is what the texts of several rules may use together: those of a namespace of Kubernetes, whose
// authors must not stop the rules of the others.
type Account struct {
	// labels is another account, for the labels of the alerts: without room for its texts, an alert must
	// still start. It is nil in this one.
	labels *Account

	mu sync.Mutex
	// kept is how many bytes their alerts keep, and owed those of the alerts whose rule is gone.
	kept int
	owed []debt
	// left is the time that the texts may take, at the time of the last look.
	left time.Duration
	at   time.Time
}

type debt struct {
	size  int
	until time.Time
}

const (
	// maxKept is far more than thousands of alerts need, with their descriptions.
	maxKept = 100 << 20
	// KeptText is what a text takes besides its characters, and keptLabel what a label takes. KeptAlert is for an
	// alert without its texts.
	KeptText  = 200
	keptLabel = 100
	KeptAlert = 500
	// maxLeft is the time that the texts may take at once, and a part of each second comes back.
	maxLeft  = 10 * time.Second
	timePart = 4
)

var errTime = &QueryError{fmt.Errorf("the texts of this namespace take too long together, they may use 1/%d of a processor", timePart)}

var errKept = &QueryError{fmt.Errorf("the alerts of this namespace have too many texts, %d MB at most", maxKept>>20)}

var errLabels = &QueryError{fmt.Errorf("the alerts of this namespace have too many labels, %d MB at most", maxKept>>20)}

// LabelsSize is about the memory that some labels take, with their names.
func LabelsSize(labels map[string]string) int {
	size := 0
	for name, value := range labels {
		size += keptLabel + len(name) + len(value)
	}
	return size
}

// NewAccount returns an account where nothing is used.
func NewAccount() *Account { return &Account{labels: &Account{}, left: maxLeft, at: time.Now()} }

// Labels returns the account of the labels of the alerts.
func (a *Account) Labels() *Account {
	if a == nil {
		return nil
	}
	return a.labels
}

// full is the error when there is no more room.
func (a *Account) full() error {
	if a.labels == nil {
		return errLabels
	}
	return errKept
}

// Unused tells whether nothing of the account would be lost.
func (a *Account) Unused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refill()
	return a.left >= maxLeft && a.total() == 0 && (a.labels == nil || a.labels.Unused())
}

// total returns what is kept and owed.
func (a *Account) total() int {
	now, all := time.Now(), a.kept
	a.owed = slices.DeleteFunc(a.owed, func(d debt) bool { return !now.Before(d.until) })
	for _, d := range a.owed {
		all += d.size
	}
	return all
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

// Keep counts what an alert keeps, and returns an error if there is too much. In both cases, Release must
// be called once it is gone.
func (a *Account) Keep(size int) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.kept += size; a.kept > maxKept || len(a.owed) > 0 && a.total() > maxKept {
		return a.full()
	}
	return nil
}

// Owe counts what is kept until a time, or returns an error if there is too much: it must then be dropped.
func (a *Account) Owe(size int, until time.Time) error {
	if a == nil || size == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.total()+size > maxKept {
		return a.full()
	}
	if last := len(a.owed) - 1; last >= 0 && a.owed[last].until.Equal(until) {
		a.owed[last].size += size
	} else {
		a.owed = append(a.owed, debt{size, until})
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

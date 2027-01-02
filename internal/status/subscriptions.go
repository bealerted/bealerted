package status

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/webpush"
)

const (
	// subscriptionsFile is the name of the data in the storage.
	subscriptionsFile = "subscriptions"
	// maxTogether is how many messages are sent at the same time.
	maxTogether = 4
	sendTimeout = 20 * time.Second
	// A message that fails is sent again after firstRetry, then twice as long each time.
	firstRetry = time.Minute
	lastRetry  = time.Hour
	// giveUp is when nobody would care any more.
	giveUp = 24 * time.Hour
	// saveInterval limits the writes while many messages are sent. A crash repeats those that were
	// sent since the last one.
	saveInterval = time.Second
)

// subscriptions are what the program keeps of the customers until it tells them.
type subscriptions struct {
	// Key identifies the program for the push services.
	Key identity `json:"key,omitzero"`
	// Waiting has one element by product and address. Its keys are random: see removal.
	Waiting map[string]subscriber `json:"waiting"`
	// Removed are those who were told, or who will never be. This has nothing about them, and only
	// tells the other instances.
	Removed map[string]removal `json:"removed"`
}

// identity is the key for the push services.
type identity struct {
	Key webpush.Key `json:"key"`
	// CreatedAt decides between the instances of a cluster: the first one wins, as browsers may
	// know it already.
	CreatedAt time.Time `json:"createdAt"`
	seq       uint64
}

// removal is when a subscriber was removed.
type removal struct {
	At  time.Time `json:"at"`
	seq uint64
}

// memory is how long the program remembers what is removed, for an instance that was stopped.
const memory = 30 * 24 * time.Hour

func newSubscriptions() subscriptions {
	return subscriptions{Waiting: map[string]subscriber{}, Removed: map[string]removal{}}
}

// find returns the key of a subscriber with the same address, or an empty text.
func (s subscriptions) find(one subscriber) string {
	for id, other := range s.Waiting {
		if other.who() == one.who() {
			return id
		}
	}
	return ""
}

func (s subscriptions) count(product string) int {
	n := 0
	for _, one := range s.Waiting {
		if one.Product == product {
			n++
		}
	}
	return n
}

// subscriber is a customer who asked to know when a product works again: by email or by a
// notification of the browser.
type subscriber struct {
	// Product also has the page: see Page.waitsFor.
	Product string                `json:"product"`
	Email   string                `json:"email,omitempty"`
	Push    *webpush.Subscription `json:"push,omitempty"`
	// Failures counts the messages that failed since FailingSince.
	Failures     int       `json:"failures,omitempty"`
	FailingSince time.Time `json:"failingSince,omitzero"`
	// AskedAt is when the customer asked for the last time. In a cluster, an instance may be sending a message
	// for what they asked before.
	AskedAt time.Time `json:"askedAt,omitzero"`
	// next is when to try again.
	next time.Time
	seq  uint64
}

// who is the same for the same person and the same product.
func (s subscriber) who() string {
	if s.Push != nil {
		return s.Product + " " + s.Push.Endpoint
	}
	return s.Product + " " + strings.ToLower(s.Email)
}

func subscriptionsLeft(directory string) bool {
	_, err := os.Stat(filepath.Join(directory, subscriptionsFile+".json"))
	return err == nil
}

// offer is what the page needs to ask for a subscription.
type offer struct {
	Email bool
	// Key is empty without notifications of the browser.
	Key string
}

// offer returns nil if nobody can subscribe. The lock must be held.
func (s *status) offer() *offer {
	c := s.current.Subscriptions
	if c == nil {
		return nil
	}
	o := &offer{Email: c.Email != nil}
	if c.Browser && !s.subscriptions.Key.Key.IsZero() {
		o.Key, _ = s.subscriptions.Key.Key.Public() // The key is valid: it was read or created here.
	}
	return o
}

// changeSubscriptions changes the subscriptions, then saves them if change tells so. They remain
// changed if the disk fails.
func (s *status) changeSubscriptions(change func(*subscriptions) (save bool)) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	s.mu.Lock()
	save := change(&s.subscriptions)
	now := time.Now()
	maps.DeleteFunc(s.subscriptions.Removed, func(_ string, r removal) bool { return now.Sub(r.At) > memory })
	kept := subscriptions{s.subscriptions.Key, maps.Clone(s.subscriptions.Waiting), maps.Clone(s.subscriptions.Removed)}
	s.unsaved = s.unsaved && !save
	s.mu.Unlock()
	s.cluster.Changed()
	if !save {
		return nil
	}
	err := s.storage.Write(subscriptionsFile, now, kept)
	if err != nil { // It is tried again: a restart must not tell the same people twice.
		s.mu.Lock()
		s.unsaved = true
		s.mu.Unlock()
	}
	return err
}

// remove forgets a subscriber, for all the instances. The lock must be held.
func (s *status) remove(id string) {
	s.seq++
	delete(s.subscriptions.Waiting, id)
	s.subscriptions.Removed[id] = removal{time.Now().UTC(), s.seq}
}

// prepareKey creates the key for the push services, once in the life of the page.
func (s *status) prepareKey(c *Config) error {
	if c.Subscriptions == nil || !c.Subscriptions.Browser || !s.key().IsZero() {
		return nil
	}
	key, err := webpush.NewKey()
	if err == nil {
		err = s.changeSubscriptions(func(all *subscriptions) bool {
			if !all.Key.Key.IsZero() { // Another instance just gave its own.
				return false
			}
			s.seq++
			all.Key = identity{key, time.Now().UTC(), s.seq}
			if s.current != nil {
				s.write() // The page has the key.
			}
			return true
		})
	}
	if err != nil {
		return fmt.Errorf("subscriptions: %w", err)
	}
	return nil
}

// forget removes those that the configuration no longer allows to tell.
func (s *status) forget(c *Config) {
	if s.storage == nil {
		return
	}
	forgotten := 0
	if err := s.changeSubscriptions(func(all *subscriptions) bool {
		for id, one := range all.Waiting {
			if !c.canTell(one) {
				delete(all.Waiting, id)
				forgotten++
			}
		}
		return forgotten > 0
	}); err != nil {
		s.Log.Error("the subscriptions are not saved", "error", err)
	}
	if forgotten > 0 {
		s.Log.Warn("subscriptions removed: the configuration no longer has their product or their channel", "count", forgotten)
	}
}

// validEmail is what browsers accept, with a domain.
var validEmail = regexp.MustCompile(`^[a-zA-Z0-9.!#$%&'*+/=?^_{|}~` + "`" + `-]{1,64}@[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)+$`)

// maxEmail is the limit of SMTP.
const maxEmail = 254

// subscribe adds a customer who asks to know when a product works again. The answer never tells
// whether the address was already there.
func (s *status) subscribe(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	c := s.current.Subscriptions
	page, _ := s.find(r)
	s.mu.Unlock()
	if c == nil || page == nil {
		http.NotFound(w, r)
		return
	}
	var one subscriber
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		// Only what a customer may choose.
		var sent struct {
			Product, Email string
			Push           *webpush.Subscription
		}
		err = json.Unmarshal(data, &sent)
		if !page.shows(sent.Product) { // It may name another page.
			sent.Product = ""
		}
		one = subscriber{Product: page.waitsFor(sent.Product), Email: strings.TrimSpace(sent.Email), Push: sent.Push}
	}
	switch {
	case err != nil:
		err = errors.New("want JSON with product, and email or push")
	case (one.Email == "") == (one.Push == nil):
		err = errors.New("want email or push")
	case !c.offers(one):
		err = errors.New("this is not offered here")
	case one.Push != nil:
		err = one.Push.Check()
	case len(one.Email) > maxEmail || !validEmail.MatchString(one.Email):
		err = errors.New("invalid email address")
	}
	if err != nil {
		reply(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	status, answer := http.StatusAccepted, ""
	id := rand.Text()
	var before *subscriber
	err = s.changeSubscriptions(func(all *subscriptions) bool {
		// A reload may have changed the configuration while the request was read.
		_, product := s.current.awaited(one.Product)
		offers := s.current.Subscriptions.offers(one)
		same := all.find(one)
		old, exists := all.Waiting[same]
		switch {
		case product == nil:
			status, answer = http.StatusNotFound, "this product is not in the configuration"
		case !offers:
			status, answer = http.StatusBadRequest, "invalid request: this is not offered here"
		case s.states[product.Name] == Operational:
			status, answer = http.StatusConflict, "this product works"
		case all.count(one.Product) >= s.current.Subscriptions.Max: // Also for those who wait already: the answer must be the same.
			status, answer = http.StatusServiceUnavailable, "too many people wait already"
		default:
			one.AskedAt = time.Now().Round(0).UTC()
			if exists {
				before, id = &old, same
				if !one.AskedAt.After(old.AskedAt) {
					one.AskedAt = old.AskedAt.Add(time.Nanosecond) // The clock of another instance is in advance.
				}
			}
			s.seq++
			one.seq = s.seq
			all.Waiting[id] = one
			return true
		}
		return false
	})
	if err != nil {
		s.Log.Error("a subscription is not saved", "error", err)
		_ = s.changeSubscriptions(func(all *subscriptions) bool {
			if before == nil {
				s.remove(id)
			} else {
				s.seq++
				before.seq = s.seq
				all.Waiting[id] = *before
			}
			return false
		})
		status, answer = http.StatusServiceUnavailable, "the subscription cannot be saved"
	}
	if status == http.StatusServiceUnavailable && err == nil {
		s.Log.Warn("a subscription is refused: subscriptions.max is reached", "product", watch.OneLine(one.Product))
	}
	if answer != "" {
		reply(w, status, answer)
		return
	}
	reply(w, status, map[string]any{})
}

// tell sends the messages, until the end of the context.
func (s *status) tell(ctx context.Context, c *Config) {
	if s.cluster != nil {
		select {
		case <-s.cluster.Ready(): // Until then, others may have told the same people.
		case <-ctx.Done():
			return
		}
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		s.tellAll(ctx, c)
		if s.cluster == nil { // Otherwise share does it.
			s.saveAgain()
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// works tells whether a product has worked for long enough to say so. The lock must be held.
func (s *status) works(p *Product, now time.Time) bool {
	since := s.worksSince[p.Name]
	return !since.IsZero() && now.Sub(since) >= p.Delay
}

// round is what happens when the messages that wait are sent.
type round struct {
	mu sync.Mutex
	// down has the servers that do not work, with the error: they are not tried for each message.
	down map[string]error
	sent map[string]int
	// failed and lost count the messages to send again, and those that never will. Those that may
	// have arrived are unknown.
	failed, lost, unknown int
	err                   error
	saved                 time.Time
}

func (s *status) tellAll(ctx context.Context, c *Config) {
	now := time.Now()
	rank := 0
	if s.cluster != nil {
		rank = s.cluster.Status().Position
	}
	due := map[string]subscriber{}
	s.mu.Lock()
	for id, one := range s.subscriptions.Waiting {
		if _, p := c.awaited(one.Product); p != nil && c.Subscriptions.offers(one) && !now.Before(one.next) && s.works(p, now) && s.turn(p, rank, c, now) {
			due[id] = one
		}
	}
	s.mu.Unlock()
	if len(due) == 0 {
		return
	}
	state := &round{down: map[string]error{}, sent: map[string]int{}, saved: now}
	queue := make(chan string)
	var workers sync.WaitGroup
	for range min(maxTogether, len(due)) {
		workers.Go(func() {
			for id := range queue {
				s.tellOne(ctx, c, id, due[id], state)
			}
		})
	}
	for id := range due {
		if ctx.Err() != nil {
			break
		}
		queue <- id
	}
	close(queue)
	workers.Wait()
	if err := s.changeSubscriptions(func(*subscriptions) bool { return true }); err != nil {
		s.Log.Error("the subscriptions are not saved: a restart would tell the same people again", "error", err)
	}
	for product, count := range state.sent {
		s.Log.Info("the subscribers know that the product works again", "product", product, "count", count)
	}
	if state.failed+state.lost+state.unknown > 0 {
		s.Log.Error("messages to the subscribers failed", "sent_again_later", state.failed, "given_up", state.lost, "maybe_received", state.unknown, "error", watch.OneLine(hide(state.err)))
	}
}

// tellOne sends one message, then forgets who receives it.
func (s *status) tellOne(ctx context.Context, c *Config, id string, one subscriber, state *round) {
	page, p := c.awaited(one.Product)
	s.mu.Lock()
	// The product may be broken again since the start of the round, which can be long, or another
	// instance may have told the same person.
	works := s.works(p, time.Now())
	_, waits := s.subscriptions.Waiting[id]
	s.mu.Unlock()
	if !works || !waits {
		return
	}
	channel := one.channel()
	state.mu.Lock()
	err := state.down[channel]
	state.mu.Unlock()
	tried := err == nil
	if tried {
		// A message that is on its way is not interrupted: nobody would know whether it arrived.
		sending, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
		err = c.Subscriptions.send(sending, c, page, p, one, s.key(), s.Log)
		cancel()
	}

	now := time.Now()
	unknown := err != nil && uncertain(err)
	gone := err == nil || unknown || final(err)
	if !gone {
		if one.FailingSince.IsZero() || one.FailingSince.Before(s.since(p.Name)) { // It failed after a previous end, not this one.
			one.Failures, one.FailingSince = 0, now
		}
		one.Failures++
		one.next = now.Add(min(firstRetry<<min(one.Failures-1, 10), lastRetry))
		gone = now.Sub(one.FailingSince) >= giveUp
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	switch {
	case err == nil:
		state.sent[p.Name]++
	case errors.Is(err, webpush.ErrGone): // The customer changed their mind.
	case unknown:
		state.unknown, state.err = state.unknown+1, err
	case gone:
		state.lost, state.err = state.lost+1, err
	default:
		state.failed, state.err = state.failed+1, err
	}
	if err != nil && broken(err) {
		state.down[channel] = err
	}
	save := now.Sub(state.saved) >= saveInterval
	if save {
		state.saved = now
	}
	_ = s.changeSubscriptions(func(all *subscriptions) bool { // The end of the round tells the error.
		if tried && err == nil {
			s.told++
		} else if tried && unknown {
			s.unknown++
		} else if tried {
			s.failed++
		}
		// Who asked again during a slow message does it for the next problem.
		if now, waits := all.Waiting[id]; waits && now.seq == one.seq {
			if gone {
				s.remove(id)
			} else {
				all.Waiting[id] = one
			}
		}
		return save
	})
}

func (s *status) key() webpush.Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subscriptions.Key.Key
}

func (s *status) since(product string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.worksSince[product]
}

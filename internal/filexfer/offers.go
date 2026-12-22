package filexfer

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

const (
	defaultOfferTTL   = 2 * time.Minute
	defaultMaxOffers  = 4
)

// Offer represents a short-lived clipboard file transfer authorized for one authenticated master.
type Offer struct {
	TransferID   string
	MasterNodeID string
	Paths        []string
	Plan         *Plan
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// OfferStore keeps active Slave->Master clipboard file offers in memory.
type OfferStore struct {
	mu        sync.Mutex
	ttl       time.Duration
	maxOffers int
	offers    map[string]*Offer
	order     []string
}

// NewOfferStore creates an OfferStore with default TTL (2m) and capacity (4).
func NewOfferStore() *OfferStore {
	return &OfferStore{
		ttl:       defaultOfferTTL,
		maxOffers: defaultMaxOffers,
		offers:    make(map[string]*Offer),
	}
}

// Create registers a new offer bound to masterNodeID and returns its random 128-bit hex transfer ID.
func (s *OfferStore) Create(masterNodeID string, paths []string, plan *Plan) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	now := time.Now()
	off := &Offer{
		TransferID:   id,
		MasterNodeID: masterNodeID,
		Paths:        append([]string(nil), paths...),
		Plan:         plan,
		CreatedAt:    now,
		ExpiresAt:    now.Add(s.ttl),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	for len(s.order) >= s.maxOffers {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.offers, oldest)
	}
	s.offers[id] = off
	s.order = append(s.order, id)
	return id
}

// Lookup returns the offer if it exists, has not expired, and belongs to masterNodeID.
func (s *OfferStore) Lookup(transferID, masterNodeID string) (*Offer, bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	off, ok := s.offers[transferID]
	if !ok || off.MasterNodeID != masterNodeID {
		return nil, false
	}
	return off, true
}

func (s *OfferStore) pruneLocked(now time.Time) {
	if len(s.order) == 0 {
		return
	}
	kept := s.order[:0]
	for _, id := range s.order {
		off, ok := s.offers[id]
		if !ok || now.After(off.ExpiresAt) {
			delete(s.offers, id)
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
}

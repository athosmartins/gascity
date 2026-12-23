package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/sling"
)

// unstableRoutedToStore is the backing store of a CachingStore. It can lose the
// gc.routed_to write (nil from SetMetadata, nothing stored) and fail the reads
// that follow it, which is what makes the cache patch itself with a value the
// store never received.
type unstableRoutedToStore struct {
	beads.Store
	loseWrite bool
	failReads int // reads that fail after the write, before the store answers again
	readErr   error
	written   bool
}

func (s *unstableRoutedToStore) SetMetadata(id, key, value string) error {
	s.written = true
	if s.loseWrite {
		return nil
	}
	return s.Store.SetMetadata(id, key, value)
}

func (s *unstableRoutedToStore) Get(id string) (beads.Bead, error) {
	if s.written && s.failReads > 0 {
		s.failReads--
		return beads.Bead{}, s.readErr
	}
	return s.Store.Get(id)
}

// routeCacheShapes are the two shapes the tests hand the router: a bare cache,
// and one under the bead-policy wrapper, the order the controller builds them in.
var routeCacheShapes = []struct {
	name string
	wrap func(*beads.CachingStore) beads.Store
}{
	{"bare cache", func(c *beads.CachingStore) beads.Store { return c }},
	{"policy-wrapped cache", func(c *beads.CachingStore) beads.Store { return wrapStoreWithBeadPolicies(c, nil) }},
}

// primedRouteCache returns a live CachingStore holding one open bead, with its
// backing store and the bead's id.
func primedRouteCache(t *testing.T, metadata map[string]string) (*beads.CachingStore, *unstableRoutedToStore, string) {
	t.Helper()
	mem := beads.NewMemStore()
	created, err := mem.Create(beads.Bead{Title: "work", Type: "task", Status: "open", Metadata: metadata})
	if err != nil {
		t.Fatalf("seed bead: %v", err)
	}
	backing := &unstableRoutedToStore{Store: mem, readErr: errors.New("store unavailable")}
	cache := beads.NewCachingStoreForTest(backing, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("prime cache: %v", err)
	}
	return cache, backing, created.ID
}

func routeToMayor(store beads.Store, id string) error {
	router := cliBeadRouter{deps: &slingDeps{Store: store}}
	return router.Route(context.Background(), sling.RouteRequest{BeadID: id, Target: "mayor"})
}

func TestCliBeadRouterDetectsALostWriteTheCachePatchedOver(t *testing.T) {
	for _, shape := range routeCacheShapes {
		t.Run(shape.name, func(t *testing.T) {
			cache, backing, id := primedRouteCache(t, nil)
			backing.loseWrite, backing.failReads = true, 1

			err := routeToMayor(shape.wrap(cache), id)
			if err == nil {
				t.Fatal("Route() = nil, want an error: the store never received gc.routed_to")
			}
			if !strings.Contains(err.Error(), "did not take effect") {
				t.Errorf("Route() error = %q, want it to say the write did not take effect", err)
			}
			if backing.failReads != 0 {
				t.Errorf("failReads = %d, want the cache's post-write refresh to have failed", backing.failReads)
			}
		})
	}
}

func TestCliBeadRouterReportsAWriteItCannotReadBackBehindACache(t *testing.T) {
	for _, shape := range routeCacheShapes {
		t.Run(shape.name, func(t *testing.T) {
			cache, backing, id := primedRouteCache(t, nil)
			backing.loseWrite, backing.failReads = true, 100

			err := routeToMayor(shape.wrap(cache), id)
			if !errors.Is(err, backing.readErr) {
				t.Fatalf("Route() = %v, want it to wrap the read error", err)
			}
			if strings.Contains(err.Error(), "did not take effect") {
				t.Errorf("Route() error = %q, a failed read must not be reported as a lost write", err)
			}
		})
	}
}

// The cache skips a write it believes is already in place, so a route another
// process has since cleared would be reported done without a single write.
func TestCliBeadRouterDetectsARouteOnlyTheCacheStillHolds(t *testing.T) {
	for _, shape := range routeCacheShapes {
		t.Run(shape.name, func(t *testing.T) {
			cache, backing, id := primedRouteCache(t, map[string]string{beadmeta.RoutedToMetadataKey: "mayor"})
			if err := backing.Store.SetMetadata(id, beadmeta.RoutedToMetadataKey, ""); err != nil {
				t.Fatalf("clear the route behind the cache: %v", err)
			}

			err := routeToMayor(shape.wrap(cache), id)
			if backing.written {
				t.Fatal("precondition: the cache should have skipped the write")
			}
			if err == nil || !strings.Contains(err.Error(), "did not take effect") {
				t.Fatalf("Route() = %v, want an error saying the route did not take effect", err)
			}
		})
	}
}

func TestCliBeadRouterAcceptsALandedWriteWhoseRefreshFailed(t *testing.T) {
	for _, shape := range routeCacheShapes {
		t.Run(shape.name, func(t *testing.T) {
			cache, backing, id := primedRouteCache(t, nil)
			backing.failReads = 1

			if err := routeToMayor(shape.wrap(cache), id); err != nil {
				t.Fatalf("Route() = %v, want nil: the write landed and the store answers again", err)
			}
			if backing.failReads != 0 {
				t.Errorf("failReads = %d, want the cache's post-write refresh to have failed", backing.failReads)
			}
		})
	}
}

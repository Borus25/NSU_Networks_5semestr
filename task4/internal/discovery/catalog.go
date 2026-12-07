package discovery

import (
	"fmt"
	"net/netip"
	"sort"
	"time"
	"unicode/utf8"

	pb "task4/internal/protocol"
)

const EntryTTL = 3 * time.Second

type Source uint8

const (
	LAN Source = iota + 1
	Course
)

type Key struct {
	Name     string
	Endpoint netip.AddrPort
}

type Entry struct {
	Key
	Source   Source
	LastSeen time.Time

	Width, Height int32
	FoodStatic    int32
	StateDelayMS  int32

	Players int
	Snakes  int
	CanPlay bool
	CanView bool
}

// Catalog is owned by the session event loop, not by UDP readers or the UI.
type Catalog struct {
	entries map[Key]Entry
}

// Apply merges one AnnouncementMsg and returns diagnostics for rejected entries.
// A rejected entry neither deletes nor refreshes an existing one.
func (c *Catalog) Apply(
	now time.Time,
	from netip.AddrPort,
	source Source,
	msg *pb.GameMessage_AnnouncementMsg,
) []error {
	if !from.IsValid() || !from.Addr().Is4() || from.Port() == 0 {
		return []error{fmt.Errorf("invalid announcement endpoint: %s", from)}
	}
	if source != LAN && source != Course {
		return []error{fmt.Errorf("invalid announcement source: %d", source)}
	}
	if msg == nil {
		return []error{fmt.Errorf("missing announcement payload")}
	}
	if c.entries == nil {
		c.entries = make(map[Key]Entry)
	}

	var rejected []error
	for i, g := range msg.GetGames() {
		entry, err := makeEntry(now, from, source, g)
		if err != nil {
			rejected = append(rejected, fmt.Errorf("announcement entry %d: %w", i, err))
			continue
		}
		c.entries[entry.Key] = entry
	}

	return rejected
}

// List removes expired entries and returns a detached, sorted list.
func (c *Catalog) List(now time.Time) []Entry {
	out := make([]Entry, 0, len(c.entries))
	for key, entry := range c.entries {
		if now.Sub(entry.LastSeen) >= EntryTTL {
			delete(c.entries, key)
			continue
		}
		out = append(out, entry)
	}

	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Endpoint.Compare(b.Endpoint) < 0
	})
	return out
}

func makeEntry(
	now time.Time,
	from netip.AddrPort,
	source Source,
	g *pb.GameAnnouncement,
) (Entry, error) {
	if g == nil || g.GetConfig() == nil || g.GetPlayers() == nil {
		return Entry{}, fmt.Errorf("missing game, config, or roster")
	}

	name := g.GetGameName()
	if len(name) == 0 || len(name) > 32 || !utf8.ValidString(name) {
		return Entry{}, fmt.Errorf("invalid game name")
	}

	cfg := g.GetConfig()
	width, height := cfg.GetWidth(), cfg.GetHeight()
	food, delay := cfg.GetFoodStatic(), cfg.GetStateDelayMs()
	if width < 10 || width > 100 || height < 10 || height > 100 ||
		food < 0 || food > 10 || delay < 100 || delay > 3000 {
		return Entry{}, fmt.Errorf("invalid config for %q", name)
	}

	players := g.GetPlayers().GetPlayers()
	if len(players) == 0 || len(players) > 6 {
		return Entry{}, fmt.Errorf("invalid participant count in %q: %d", name, len(players))
	}

	snakes := 0
	for _, p := range players {
		if p == nil || p.Status == nil {
			return Entry{}, fmt.Errorf("missing participant status in %q", name)
		}
		switch p.GetStatus() {
		case pb.PlayerStatus_PLAYING:
			snakes++
		case pb.PlayerStatus_VIEWING:
		default:
			return Entry{}, fmt.Errorf("unknown participant status in %q", name)
		}
	}
	if snakes > 4 {
		return Entry{}, fmt.Errorf("too many playing participants in %q: %d", name, snakes)
	}

	return Entry{
		Name: name, Endpoint: from,
		Source:       source,
		LastSeen:     now,
		Width:        width,
		Height:       height,
		FoodStatic:   food,
		StateDelayMS: delay,
		Players:      len(players),
		Snakes:       snakes,
		CanPlay:      len(players) < 6 && snakes < 4 && g.GetCanJoin(),
		CanView:      len(players) < 6,
	}, nil
}

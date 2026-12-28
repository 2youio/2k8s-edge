package cache

import "time"

const (
	pruneEvery = time.Hour
	// maxGap is the longest time between two calls of SeenOnline that counts as online.
	maxGap = 2 * pruneEvery

	stateOnline = "online-time"
)

// onlineTime is a clock that stands still while the node is offline or off. Retention counts by
// it: what a node holds must not go by its age offline, nor soon after.
type onlineTime struct {
	Seen  time.Time `json:"seen"`  // when the node was last known to be online
	Clock time.Time `json:"clock"` // what the clock said then
}

// Online is what the clock says at now.
func (s *Store) Online(now time.Time) time.Time {
	o := s.online.Load()
	return o.Clock.Add(min(max(now.Sub(o.Seen), 0), maxGap))
}

// SeenOnline keeps the clock going: the cache calls it every pruneEvery while the tunnel is up.
func (s *Store) SeenOnline(now time.Time) error {
	return s.setOnline(onlineTime{Seen: now, Clock: s.Online(now)})
}

func (s *Store) setOnline(o onlineTime) error {
	if err := s.putRecord(bucketState, stateOnline, o); err != nil {
		return err
	}
	s.online.Store(&o)
	return nil
}

func (s *Store) loadOnline() error {
	var o onlineTime
	if err := s.record(bucketState, stateOnline, &o); err != nil {
		return err
	}
	if o.Seen.IsZero() {
		now := time.Now()
		o, s.created = onlineTime{Seen: now, Clock: now}, true // stored by keepOnline
	}
	s.online.Store(&o)
	return nil
}

// keepOnline stores the time of a new file. A stop before that leaves it new: its time is no sign that anything was online.
func (s *Store) keepOnline() error {
	if !s.created {
		return nil
	}
	return s.setOnline(*s.online.Load())
}

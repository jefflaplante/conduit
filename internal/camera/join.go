package camera

import (
	"context"
	"time"
)

// Playing a recording means asking for one short export after the other and
// making one stream of them. An export starts at a keyframe, so it begins
// earlier than asked and repeats the end of the one before; its file does not
// say by how much. The repeated pictures are bit for bit the same, so they
// are found by comparing: the join is exact whatever the clock says.
//
// The clock time of a picture follows from an estimate: a file that is longer
// than asked began that much early (its end is the one asked for). Each join
// says whether that is so, or the file ran on past its end instead
// (Footage.learn).

const (
	// joinSlack: files that do not repeat pictures are adjacent when their
	// estimated times are this close.
	joinSlack = 700 * time.Millisecond
	// clockDrift is how far the estimate of a joined file may be from the
	// running clock before the clock is set anew.
	clockDrift = 1500 * time.Millisecond
	shortBy    = time.Second
)

// placed is a file's place in the stream.
type placed struct {
	*movie
	first int       // the first picture that is new
	shift int64     // what to add to the file's times, in the video's units
	wall  time.Time // the clock time of the file's time 0
	gap   bool      // time is missing before it
	reset bool      // the players must start anew: other parameters
}

// track is where the last file of a stream ended.
type track struct {
	have bool
	file *movieTrack
	sums []uint64  // its pictures
	end  int64     // stream time after its last picture
	wall time.Time // the clock time of stream time 0
	last time.Time // the clock time at end
}

func sumsOf(m *movie) ([]uint64, error) {
	out := make([]uint64, len(m.video.samples))
	for i, s := range m.video.samples {
		b, err := m.read(s)
		if err != nil {
			return nil, err
		}
		out[i] = sampleSum(b)
	}
	return out, nil
}

// began estimates the clock time of a file's time 0.
func (f *Footage) began(m *movie, from, to time.Time) time.Time {
	v := m.video
	first := v.dur(v.samples[0].at)
	if first < -100*time.Millisecond {
		return from // the file itself says what lies before the start
	}
	f.mu.Lock()
	late := f.early < 0
	f.mu.Unlock()
	extra := v.length() - to.Sub(from)
	if late && extra > 0 {
		return from.Add(-first)
	}
	return to.Add(-v.length() - first)
}

// place finds where m, the export of [from, to), goes after t. ok is false
// when it holds nothing new.
func (f *Footage) place(t *track, m *movie, from, to time.Time) (p placed, ok bool, err error) {
	v := m.video
	sums, err := sumsOf(m)
	if err != nil {
		return p, false, err
	}
	p = placed{movie: m, wall: f.began(m, from, to)}
	last := v.samples[len(v.samples)-1]
	defer func() {
		if ok {
			t.have, t.file, t.sums = true, v, sums
			t.end = last.at + last.last + p.shift
			t.wall = p.wall.Add(-v.dur(p.shift))
			t.last = t.wall.Add(v.dur(t.end))
		}
	}()
	if !t.have {
		p.shift = v.scale - v.samples[0].at // a second of room for the sound before it
		return p, true, nil
	}
	if !sameParams(t.file, v) {
		p.reset = true
		p.shift = t.end*v.scale/t.file.scale - v.samples[0].at
		p.gap = p.wall.Add(v.dur(v.samples[0].at)).Sub(t.last) > joinSlack
		return p, true, nil
	}
	if first, shift, found := t.overlap(v, sums); found {
		if first == len(v.samples) {
			return p, false, nil
		}
		repeated := v.dur(t.end - shift - v.samples[0].at)
		f.learn(t.file.length(), v.length(), to.Sub(from), repeated)
		p.first, p.shift = first, shift
		running := t.wall.Add(v.dur(shift))
		if d := p.wall.Sub(running); d < clockDrift && d > -clockDrift {
			p.wall = running
		}
		return p, true, nil
	}
	// Nothing is repeated: it follows directly, or time is missing.
	start := p.wall.Add(v.dur(v.samples[0].at))
	if start.Before(t.last.Add(-joinSlack)) {
		// It begins before the end of the last one and yet has none of its
		// pictures: begin where that one ended.
		for i, s := range v.samples {
			if s.key && !p.wall.Add(v.dur(s.at)).Before(t.last.Add(-joinSlack)) {
				p.first = i
				break
			}
		}
		if p.first == 0 {
			return p, false, nil
		}
		start = p.wall.Add(v.dur(v.samples[p.first].at))
	}
	p.shift = t.end - v.samples[p.first].at
	if start.Sub(t.last) > joinSlack {
		p.gap = true
	} else {
		p.wall = t.wall.Add(v.dur(p.shift))
	}
	return p, true, nil
}

// overlap finds the last file's pictures at the start of the next one: its
// first picture among them, and the same ones after it up to the end.
func (t *track) overlap(v *movieTrack, sums []uint64) (first int, shift int64, found bool) {
	old := t.file.samples
	base := t.end - old[len(old)-1].at - old[len(old)-1].last // stream time of the old file's 0
	for i := len(old) - 1; i >= 0; i-- {
		if t.sums[i] != sums[0] || old[i].key != v.samples[0].key {
			continue
		}
		n := min(len(old)-i, len(sums))
		same := true
		for j := range n {
			if t.sums[i+j] != sums[j] {
				same = false
				break
			}
		}
		if same {
			return n, old[i].at + base - v.samples[0].at, true
		}
	}
	return 0, 0, false
}

// learn takes from an exact join what a file's extra length is: pictures
// before the start asked for, or after the end.
func (f *Footage) learn(before, after, asked, repeated time.Duration) {
	// Began early: the next one repeats as much as it is too long. Ends
	// late: as much as the one before is too long.
	early, late := (after - asked - repeated).Abs(), (before - asked - repeated).Abs()
	if (early-late).Abs() < 300*time.Millisecond || min(early, late) > 300*time.Millisecond {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if early < late {
		f.early = min(f.early+1, 3)
	} else {
		f.early = max(f.early-1, -3)
	}
}

// anchor settles which side of a file shorter than asked is missing: a part
// of it from the start on tells.
func (f *Footage) anchor(ctx context.Context, id, quality string, m *movie, from, to time.Time) (time.Time, time.Time) {
	if to.Sub(from)-m.video.length() < shortBy {
		return from, to
	}
	head := min(3*time.Second, to.Sub(from)/2)
	part, err := f.export(ctx, id, quality, from, from.Add(head), chunkLimit)
	if err != nil || part.video.length() < head/2 {
		return from, to // the start is missing: what there is ends at to
	}
	sums, err1 := sumsOf(part)
	all, err2 := sumsOf(m)
	if err1 != nil || err2 != nil || !sameParams(part.video, m.video) || sums[0] != all[0] {
		return from, to
	}
	// It has the start, so the end is missing.
	began := f.began(part, from, from.Add(head))
	return from, began.Add(m.video.length() + m.video.dur(m.video.samples[0].at))
}

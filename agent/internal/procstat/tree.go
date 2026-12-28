package procstat

import "time"

// id is a process for as long as the machine runs: a process id is used again in time, and the
// moment it began tells the two apart.
type id struct {
	pid     int
	started uint64
}

// entry is one row of the process table.
type entry struct {
	id
	ppid, pgid int
}

// Table is the machine's processes at one moment. It is read once for all the trees that are
// brought up to date with it.
type Table struct {
	byPID           map[int]entry
	children, group map[int][]entry
}

// ReadTable reads the process table. ok is false if the system does not let it be read.
func ReadTable() (*Table, bool) {
	entries, ok := readEntries()
	if !ok {
		return nil, false
	}
	return newTable(entries), true
}

func newTable(entries []entry) *Table {
	t := &Table{byPID: map[int]entry{}, children: map[int][]entry{}, group: map[int][]entry{}}
	for _, e := range entries {
		t.byPID[e.pid] = e
		t.children[e.ppid] = append(t.children[e.ppid], e)
		t.group[e.pgid] = append(t.group[e.pgid], e)
	}
	return t
}

// Tree is a process and everything that descends from it, as a run of work is: also what moved
// to a session or a process group of its own, and what the system gave to process 1 when the
// parent it had exited. A process stays in the tree from when it is first seen there, whatever
// becomes of its parent. One that starts, loses its parent and leaves its process group, all
// between two updates, is missed.
//
// Its CPU time only grows. It keeps what processes that have gone used: the kernel adds that to
// the parent that waited for one, so only what the tree had not already counted for it is taken
// from there. That way also the many short processes that come and go between two updates are
// counted, by way of whoever waited for them.
//
// A Tree is not safe for use by several goroutines at once.
type Tree struct {
	pid   int
	root  id
	known map[id]*member // what is in it, and its first process always; nil until that is found
	// groups are the process groups that one of its processes led.
	groups map[int]bool
	// owed is what the tree has counted for processes that its first process waited for, since
	// that one was last read.
	owed         time.Duration
	cpu          time.Duration
	memory, peak uint64
	readable     bool
}

type member struct {
	parent id
	last   own
}

// NewTree is the tree of a process that is running, or that its parent has not waited for yet.
func NewTree(pid int) *Tree { return &Tree{pid: pid, groups: map[int]bool{}} }

// Update looks at the tree as it is in a table read just now.
func (r *Tree) Update(t *Table) { r.update(t, readOwn) }

func (r *Tree) update(t *Table, read func(pid int) (own, bool)) {
	if r.known == nil {
		e, ok := t.byPID[r.pid]
		if !ok {
			return
		}
		r.root = e.id
		r.known = map[id]*member{r.root: {}}
	}

	// What is in the tree now: what was and still runs, what is in a group one of its processes
	// led, and all that descends from those.
	now := map[id]entry{}
	var queue []entry
	join := func(e entry) {
		if _, in := now[e.id]; !in {
			now[e.id] = e
			queue = append(queue, e)
		}
	}
	for k := range r.known {
		if e, ok := t.byPID[k.pid]; ok && e.id == k {
			join(e)
		}
	}
	joinGroup := func(g int) {
		for _, e := range t.group[g] {
			// The first process is the oldest: what is older has the group's number by chance.
			if e.started >= r.root.started {
				join(e)
			}
		}
	}
	for g := range r.groups {
		// An id is not used again while a group has it, so with a stranger for its leader, or
		// with nobody in it, the group is over.
		if leader, ok := t.byPID[g]; len(t.group[g]) == 0 || ok && r.known[leader.id] == nil {
			delete(r.groups, g)
			continue
		}
		joinGroup(g)
	}
	for len(queue) > 0 {
		e := queue[0]
		queue = queue[1:]
		for _, c := range t.children[e.pid] {
			join(c)
		}
		if e.pid == e.pgid && !r.groups[e.pgid] {
			r.groups[e.pgid] = true
			joinGroup(e.pgid)
		}
	}

	// What has gone was waited for by its parent, or with that gone too by its parent's, whose
	// count of its children's time now holds what the tree counted already.
	counted := map[id]time.Duration{}
	for k, m := range r.known {
		if _, here := now[k]; here || k == r.root {
			continue
		}
		p := m.parent
		for p != r.root {
			if _, here := now[p]; here {
				break
			}
			pm, ok := r.known[p]
			if !ok {
				p = id{}
				break
			}
			p = pm.parent
		}
		counted[p] += m.last.self + m.last.children
	}

	r.memory = 0
	for k, e := range now {
		m := r.known[k]
		if m == nil {
			m = &member{}
			r.known[k] = m
		}
		m.parent = t.byPID[e.ppid].id
		u, ok := read(e.pid)
		if !ok {
			// Ended and not waited for yet, or not this account's to read.
			m.last.children += counted[k]
			continue
		}
		r.readable = r.readable || k == r.root
		r.cpu += max(0, u.self-m.last.self) + max(0, u.children-m.last.children-counted[k])
		m.last = own{self: max(u.self, m.last.self), children: max(u.children, m.last.children)}
		r.memory += u.memory
	}
	r.peak = max(r.peak, r.memory)
	if _, here := now[r.root]; !here {
		r.owed += counted[r.root]
	}
	for k := range r.known {
		if _, here := now[k]; !here && k != r.root {
			delete(r.known, k)
		}
	}
}

// End takes in what the kernel counted for the first process once it was waited for: its own CPU
// time and that of every child it waited for. The tree's is never less.
func (r *Tree) End(cpu time.Duration) {
	if r.known != nil {
		last := r.known[r.root].last
		r.cpu += max(0, cpu-last.self-last.children-r.owed)
	}
	r.cpu = max(r.cpu, cpu)
	r.memory = 0
}

// Usage is what the tree has used so far, and the most memory it held at once at any update. ok
// is false until its first process has been read, and stays so if that is not this account's
// to read.
func (r *Tree) Usage() (u Usage, peak uint64, ok bool) {
	return Usage{CPU: r.cpu, Memory: r.memory}, r.peak, r.readable
}

package agent

import "github.com/my-compute-cloud/mcc/agent/internal/protocol"

// A final status that was sent may still not have been recorded: the control plane can fail to
// write it down, and a connection can take a message and end before it is read. Nothing says so,
// and an assignment nobody ends holds its slot in the control plane's count. So the agent says
// how work ended again, in its next hellos and in the heartbeats that list what it has, some
// times over, and then forgets it. To a control plane that did record it, that says nothing new.

// endedTimes is how many hellos and heartbeats say how work ended before it is forgotten: with
// one such heartbeat about every minute, some ten minutes.
const endedTimes = 10

// endedWork is work whose final state has been sent.
type endedWork struct {
	report protocol.AssignmentReport
	told   int
}

// report is what a hello or a heartbeat says of an assignment. c.mu is held.
func (as *assignment) report() protocol.AssignmentReport {
	return protocol.AssignmentReport{AssignmentID: as.id, State: as.state, Reason: as.reason, Code: as.code, ExitCode: as.exitCode}
}

// endedLocked lets go of an assignment whose final state has been sent, and keeps only how it
// ended. c.mu is held.
func (c *cloud) endedLocked(as *assignment) {
	if c.assignments[as.id] != as {
		return // let go of already
	}
	delete(c.assignments, as.id)
	c.ended[as.id] = &endedWork{report: as.report()}
}

// toldEnded notes that reports have been sent, in a hello or a heartbeat.
func (c *cloud) toldEnded(reports []protocol.AssignmentReport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range reports {
		if !isTerminal(r.State) {
			continue
		}
		if as := c.assignments[r.AssignmentID]; as != nil {
			c.endedLocked(as)
		}
		if e := c.ended[r.AssignmentID]; e != nil {
			if e.told++; e.told >= endedTimes {
				delete(c.ended, r.AssignmentID)
			}
		}
	}
}

// sendEnded sends the final status of work that ended while there was no connection to send it on.
func (c *cloud) sendEnded() {
	c.mu.Lock()
	var ids []string
	for id, as := range c.assignments {
		if isTerminal(as.state) {
			ids = append(ids, id)
		}
	}
	c.mu.Unlock()
	for _, id := range ids {
		c.sendState(id)
	}
}

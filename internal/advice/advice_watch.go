package advice

import (
	"log"
	"time"

	"github.com/asdl/hub/internal/nodes"
	"github.com/asdl/hub/internal/notify"
)

// alertAfter is how many checks in a row a critical problem must persist before it is announced, so a spike
// that clears by itself does not page anyone.
const alertAfter = 2

// adviceWatch remembers which critical problems have been seen and which have been announced.
type adviceWatch struct {
	streak   map[string]int  // "machine/code" -> consecutive checks it has been critical
	announce map[string]bool // already announced, until it clears
}

func newAdviceWatch() *adviceWatch {
	return &adviceWatch{streak: map[string]int{}, announce: map[string]bool{}}
}

// observe takes the critical problems present now ("machine/code" -> advice) and returns the ones to announce
// now: critical for alertAfter checks in a row and not announced yet. A problem that clears can be announced again.
func (w *adviceWatch) observe(now map[string]Advice) map[string]Advice {
	out := map[string]Advice{}
	for k := range w.streak {
		if _, ok := now[k]; !ok {
			delete(w.streak, k)
			delete(w.announce, k)
		}
	}
	for k, a := range now {
		w.streak[k]++
		if w.streak[k] >= alertAfter && !w.announce[k] {
			w.announce[k] = true
			out[k] = a
		}
	}
	return out
}

// criticals picks the critical advice out of a report, keyed by machine and code.
func criticals(hub HubAdvice, nodes []MachineAdvice) map[string]Advice {
	m := map[string]Advice{}
	for _, a := range hub.Advice {
		if a.Severity == AdviceCritical {
			m["Hub server/"+a.Code] = a
		}
	}
	for _, n := range nodes {
		for _, a := range n.Advice {
			// An offline node already has its own "node offline" notification.
			if a.Severity == AdviceCritical && a.Code != "offline" {
				m[n.Name+"/"+a.Code] = a
			}
		}
	}
	return m
}

// StartWatcher checks every two minutes and sends a notification for each new critical problem.
func (s *AdviceService) StartWatcher() {
	w := newAdviceWatch()
	go func() {
		// Give nodes time to send their first heartbeat after the Hub starts.
		time.Sleep(nodes.OfflineGrace)
		for range time.Tick(2 * time.Minute) {
			hub, nodes := s.Report()
			for k, a := range w.observe(criticals(hub, nodes)) {
				machine := k[:len(k)-len(a.Code)-1]
				msg := a.Detail
				if a.Action != "" {
					msg += "\n" + a.Action
				}
				log.Printf("resource alert: %s: %s", machine, a.Title)
				notify.Send(notify.Event{Type: notify.EventResourceAlert, Level: notify.LevelError, Title: machine + ": " + a.Title, Message: msg, URL: notify.Link("/nodes"), Node: machine})
			}
		}
	}()
}

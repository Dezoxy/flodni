package warmer

import "testing"

func TestNextTicketDispatchOrWithdrawal(t *testing.T) {
	for range 200 {
		ticket := NewNextTicket()
		start := make(chan struct{})
		result := make(chan bool)
		go func() { <-start; result <- ticket.dispatch() }()
		close(start)
		withdrawn := ticket.Withdraw()
		if dispatched := <-result; dispatched == withdrawn || ticket.Withdrawn() != withdrawn {
			t.Fatal("dispatch and withdrawal must have exactly one winner")
		}
		if ticket.Withdraw() || ticket.dispatch() != !withdrawn {
			t.Fatal("a second withdrawal or a resumed fill changed the decision")
		}
		select {
		case <-ticket.done:
			if !withdrawn {
				t.Fatal("active attempt interrupted")
			}
		default:
			if withdrawn {
				t.Fatal("waiting worker not signalled")
			}
		}
	}
}

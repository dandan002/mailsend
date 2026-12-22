package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dandan002/mailsend/internal/message"
	"github.com/dandan002/mailsend/internal/store"
)

// These run the real store through every ordering of small cases, the ones spec/ checks on paper.

func oneAgent(t *testing.T, st *store.Store) store.Agent {
	ctx := context.Background()
	org, err := st.Org(ctx, "default")
	must(t, err)
	must(t, st.AddDomain(ctx, store.Domain{OrgID: org, Name: "a.example", VerifyToken: "v", DKIMSelector: "s", DKIMKeySealed: []byte("x"), DKIMPublic: "x"}))
	d, err := st.Domain(ctx, org, "a.example")
	must(t, err)
	a, err := st.CreateAgent(ctx, d, store.NewAgent{LocalPart: "bot", KeyHash: []byte("k")})
	must(t, err)
	return a
}

// Two workers take the same email, because the first was slow. Whatever each hears from the relay, whichever records
// first, and whenever the agent is suspended, what's recorded must be true.
func TestTwoWorkersEveryWay(t *testing.T) {
	st, pool := database(t)
	ctx := context.Background()
	a := oneAgent(t, st)
	rcpts := []string{"r1@x.example", "r2@x.example"}
	_, err := st.AddWebhook(ctx, a, "https://app.example.com", store.Events, []byte("x"))
	must(t, err)

	outcome := func(n int) (o store.Outcome) {
		o.RetryIn, o.Error = time.Hour, "later"
		for _, r := range rcpts {
			switch n % 3 {
			case 0:
				o.Accepted = append(o.Accepted, r)
			case 1:
				o.Refused = append(o.Refused, store.Refusal{Rcpt: r, Why: "no"})
			}
			n /= 3
		}
		return o
	}
	cases := 0
	for one := range 9 {
		for two := range 9 {
			for _, firstRecords := range []int{0, 1} {
				for suspendAt := range 4 { // before either records, between, after both, or never
					cases++
					m, err := st.Queue(ctx, store.Queued{Agent: a, Out: message.Outgoing{MessageID: "<m@a.example>", From: message.Address{Address: a.Address}, To: rcpts, Subject: "x", Text: "x"}, Raw: []byte("x")})
					must(t, err)
					jobs := [2]store.Job{}
					for i := range jobs {
						jobs[i], err = st.Claim(ctx)
						must(t, err)
						_, err = pool.Exec(ctx, `update messages set next_attempt_at = now() where id = $1`, m.ID)
						must(t, err)
					}
					outcomes := [2]store.Outcome{outcome(one), outcome(two)}
					suspend := func(now int) {
						if now == suspendAt {
							must(t, st.Suspend(ctx, a.ID))
						}
					}
					suspend(0)
					must(t, st.Record(ctx, jobs[firstRecords], outcomes[firstRecords]))
					suspend(1)
					must(t, st.Record(ctx, jobs[1-firstRecords], outcomes[1-firstRecords]))
					suspend(2)

					var status string
					var pending, refused, events []string
					must(t, pool.QueryRow(ctx, `select status, pending_rcpts, refused, coalesce((select array_agg(type order by created_at) from webhook_deliveries where message_id = m.id), '{}') from messages m where id = $1`, m.ID).Scan(&status, &pending, &refused, &events))
					got := map[string]bool{}
					for _, o := range outcomes {
						for _, r := range o.Accepted {
							got[r] = true
						}
					}
					bad := ""
					for _, r := range rcpts {
						wasRefused := slices.ContainsFunc(refused, func(s string) bool { return strings.HasPrefix(s, r) })
						switch {
						case status == "queued" && got[r] && slices.Contains(pending, r):
							bad = r + " has it, and would be sent it again"
						case !got[r] && !wasRefused && !slices.Contains(pending, r):
							bad = r + " was forgotten"
						}
					}
					switch {
					case status == "failed" && len(got) > 0:
						bad = "it's called failed, but someone got it"
					case status == "sent" && len(got) == 0:
						bad = "it's called sent, but nobody got it"
					case status == "sent" && len(pending) > 0 && suspendAt == 3:
						bad = "it's called sent, with someone still to reach"
					case status == "queued" && suspendAt != 3:
						bad = "it's still queued for a suspended agent"
					case len(events) > 0 && status == "queued", len(events) > 0 && events[len(events)-1] != "message."+status:
						bad = "the app was told otherwise"
					}
					if bad != "" {
						t.Fatalf("%s: outcomes %d and %d, %d records first, suspended at %d: %s, pending %v, refused %v, events %v", bad, one, two, firstRecords, suspendAt, status, pending, refused, events)
					}
					must(t, st.Resume(ctx, a.ID))
					_, err = pool.Exec(ctx, `delete from messages`)
					must(t, err)
				}
			}
		}
	}
	t.Logf("%d cases", cases)
}

// The same for a webhook event, which an app may also have asked for again.
func TestTwoDeliveriesEveryWay(t *testing.T) {
	st, pool := database(t)
	ctx := context.Background()
	a := oneAgent(t, st)
	w, err := st.AddWebhook(ctx, a, "https://app.example.com", store.Events, []byte("x"))
	must(t, err)
	type result struct {
		problem string
		retryIn time.Duration
	}
	results := []result{{}, {"no", time.Hour}, {"no", 0}}
	for one, r1 := range results {
		for two, r2 := range results {
			for _, first := range []int{0, 1} {
				for retryAt := range 4 { // before the second takes it, before either records, between, or never
					d, err := st.TestWebhook(ctx, a.ID, w.ID)
					must(t, err)
					retry := func(now int) {
						if now == retryAt {
							_, err := st.RetryDelivery(ctx, a.ID, w.ID, d.ID)
							must(t, err)
						}
					}
					jobs := [2]store.WebhookJob{}
					jobs[0], err = st.ClaimWebhook(ctx, nil)
					must(t, err)
					_, err = pool.Exec(ctx, `update webhook_deliveries set next_attempt_at = now()`)
					must(t, err)
					retry(0)
					jobs[1], err = st.ClaimWebhook(ctx, nil)
					must(t, err)
					rs := [2]result{r1, r2}
					retry(1)
					must(t, st.RecordDelivery(ctx, jobs[first], 200, rs[first].problem, rs[first].retryIn))
					retry(2)
					must(t, st.RecordDelivery(ctx, jobs[1-first], 200, rs[1-first].problem, rs[1-first].retryIn))
					var status string
					must(t, pool.QueryRow(ctx, `select status from webhook_deliveries where id = $1`, d.ID).Scan(&status))
					took := r1.problem == "" || r2.problem == ""
					if status == "failed" && took || status == "delivered" && !took {
						t.Fatalf("results %d and %d, %d records first, asked again at %d: called %s", one, two, first, retryAt, status)
					}
					_, err = pool.Exec(ctx, `delete from webhook_deliveries`)
					must(t, err)
				}
			}
		}
	}
}

// Mail can arrive in any order. However the messages of a conversation answer each other, and whichever of them this
// agent gets, they belong together, and apart from everything else.
func TestThreadsInEveryOrder(t *testing.T) {
	st, pool := database(t)
	ctx := context.Background()
	a := oneAgent(t, st)
	const n = 4
	var orders [][]int
	var permute func([]int, []int)
	permute = func(done, left []int) {
		// Every order of every selection, since some may never reach this agent.
		if len(done) > 1 {
			orders = append(orders, slices.Clone(done))
		}
		for i, x := range left {
			permute(append(slices.Clone(done), x), append(slices.Clone(left[:i]), left[i+1:]...))
		}
	}
	permute(nil, []int{0, 1, 2, 3})
	cases := 0
	for shape := range 1 * 2 * 3 { // message k answers any before it: 1 choice, then 2, then 3
		parent := [n]int{-1, 0, shape % 2, shape / 2 % 3}
		for _, order := range orders {
			cases++
			id := func(k int) string { return fmt.Sprintf("<%d-%d@x.example>", cases, k) }
			for _, k := range order {
				h := fmt.Sprintf("From: ana@x.example\r\nSubject: s\r\nMessage-ID: %s\r\n", id(k))
				if parent[k] >= 0 {
					refs := ""
					for p := parent[k]; p >= 0; p = parent[p] {
						refs = id(p) + " " + refs
					}
					h += "In-Reply-To: " + id(parent[k]) + "\r\nReferences: " + refs + "\r\n"
				}
				raw := []byte(h + "\r\nhi\r\n")
				must(t, st.SaveInbound(ctx, []store.Inbound{{Agent: a, DeliveredTo: []string{a.Address}, Parsed: message.Parse(raw, "ana@x.example"), Raw: raw}}))
			}
			var threads int
			must(t, pool.QueryRow(ctx, `select count(distinct thread_id) from messages where message_id like $1`, fmt.Sprintf("<%d-%%", cases)).Scan(&threads))
			if threads != 1 {
				t.Fatalf("answers %v, arriving %v: split into %d", parent, order, threads)
			}
		}
	}
	var threads int
	must(t, pool.QueryRow(ctx, `select count(distinct thread_id) from messages`).Scan(&threads))
	if threads != cases {
		t.Errorf("%d conversations became %d", cases, threads)
	}
	t.Logf("%d cases", cases)
}

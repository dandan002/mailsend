------------------------------- MODULE Outbox -------------------------------
(* One email in the outbox (store.Claim, outbound.send, store.Record).      *)
(* Workers take it, hand it to the relay for each recipient, and record how *)
(* it went. A worker can stop at any point, or be so slow that its claim    *)
(* runs out and another takes the email too.                                *)
EXTENDS Naturals, FiniteSets
CONSTANTS Rcpts, Workers, MaxAttempts, MaxCrashes, MaxSlow,
          CanSuspend,
          Merge   \* FALSE is how it was first written, which the checker found wrong

VARIABLES status, pending, refused, sentAt, attempts, due, \* the row
          job,                                             \* what each worker holds
          got, settled, crashes, slow, suspended                 \* for checking only
vars == <<status, pending, refused, sentAt, attempts, due, job, got, settled, crashes, slow, suspended>>

Idle == [at |-> "idle"]
Init == /\ status = "queued" /\ pending = Rcpts /\ refused = {} /\ sentAt = FALSE
        /\ attempts = 0 /\ due = TRUE
        /\ job = [w \in Workers |-> Idle]
        /\ got = [r \in Rcpts |-> 0] /\ settled = {} /\ crashes = 0 /\ slow = 0 /\ suspended = FALSE

Claim(w) == /\ job[w].at = "idle" /\ status = "queued" /\ due
            /\ attempts' = attempts + 1 /\ due' = FALSE
            /\ job' = [job EXCEPT ![w] = [at |-> "claimed", rcpts |-> pending, attempt |-> attempts + 1]]
            /\ UNCHANGED <<status, pending, refused, sentAt, got, settled, crashes, slow, suspended>>

(* The relay takes it for some, refuses some for good, and puts off the rest. *)
(* On the last attempt, being put off is final.                               *)
Relay(w) == /\ job[w].at = "claimed"
            /\ \E yes \in SUBSET job[w].rcpts : \E no \in SUBSET (job[w].rcpts \ yes) :
                 LET later == job[w].rcpts \ (yes \cup no)
                     last  == job[w].attempt >= MaxAttempts
                 IN /\ job' = [job EXCEPT ![w] = [at |-> "answered", rcpts |-> job[w].rcpts, attempt |-> job[w].attempt,
                                                  yes |-> yes, no |-> IF last THEN no \cup later ELSE no,
                                                  retry |-> IF last THEN {} ELSE later]]
                    /\ got' = [r \in Rcpts |-> IF r \in yes THEN got[r] + 1 ELSE got[r]]
            /\ UNCHANGED <<status, pending, refused, sentAt, attempts, due, settled, crashes, slow, suspended>>

RecordOld(w) == LET j == job[w] IN
  IF status # "queued" THEN UNCHANGED <<status, pending, refused, sentAt, due>>
  ELSE /\ sentAt' = (sentAt \/ j.yes # {})
       /\ refused' = refused \cup j.no
       /\ pending' = j.retry
       /\ status' = IF j.retry # {} THEN "queued" ELSE IF sentAt' THEN "sent" ELSE "failed"
       /\ due' = FALSE

(* Each worker takes away only what it settled, so the order they record in   *)
(* doesn't matter, and an email someone got is never left as failed. Only the *)
(* latest claim says when to try next.                                        *)
RecordMerge(w) == LET j == job[w] IN
  IF status = "queued" \/ (status = "failed" /\ j.yes # {})
  THEN /\ sentAt' = (sentAt \/ j.yes # {})
       /\ pending' = pending \ (j.yes \cup j.no)
       /\ refused' = refused \cup (j.no \cap pending)
       /\ status' = IF status = "queued" /\ pending' # {} THEN "queued" ELSE IF sentAt' THEN "sent" ELSE "failed"
       /\ due' = IF j.attempt = attempts THEN FALSE ELSE due
  ELSE UNCHANGED <<status, pending, refused, sentAt, due>>

Record(w) == /\ job[w].at = "answered"
             /\ IF Merge THEN RecordMerge(w) ELSE RecordOld(w)
             /\ settled' = settled \cup job[w].yes
             /\ job' = [job EXCEPT ![w] = Idle]
             /\ UNCHANGED <<attempts, got, crashes, slow, suspended>>

Crash(w) == /\ job[w].at # "idle" /\ crashes < MaxCrashes
            /\ crashes' = crashes + 1 /\ job' = [job EXCEPT ![w] = Idle]
            /\ UNCHANGED <<status, pending, refused, sentAt, attempts, due, got, settled, slow, suspended>>

(* The wait before trying again is over, or the claim of a worker that stopped ran out. *)
Working == \E w \in Workers : job[w].at # "idle" /\ job[w].attempt = attempts
Due == /\ status = "queued" /\ ~due /\ ~Working
       /\ due' = TRUE
       /\ UNCHANGED <<status, pending, refused, sentAt, attempts, job, got, settled, crashes, slow, suspended>>
(* A worker is so slow that its claim runs out while it's still at it. *)
Slow == /\ status = "queued" /\ ~due /\ Working /\ slow < MaxSlow
        /\ due' = TRUE /\ slow' = slow + 1
        /\ UNCHANGED <<status, pending, refused, sentAt, attempts, job, got, settled, crashes, suspended>>

(* Suspending the agent stops whatever hasn't gone. *)
Suspend == /\ CanSuspend /\ ~suspended /\ suspended' = TRUE
           /\ status' = IF status # "queued" THEN status ELSE IF Merge /\ sentAt THEN "sent" ELSE "failed"
           /\ UNCHANGED <<pending, refused, sentAt, attempts, due, job, got, settled, crashes, slow>>

Next == Due \/ Slow \/ Suspend \/ \E w \in Workers : Claim(w) \/ Relay(w) \/ Record(w) \/ Crash(w)
Spec == Init /\ [][Next]_vars /\ WF_vars(Due)
             /\ \A w \in Workers : WF_vars(Claim(w)) /\ WF_vars(Relay(w)) /\ WF_vars(Record(w))

-----------------------------------------------------------------------------
Quiet == \A w \in Workers : job[w].at = "idle"

(* Nobody is dropped: an email called sent went to, or was refused by, everyone on it. *)
NobodyForgotten == status = "sent" /\ ~suspended => \A r \in Rcpts : got[r] > 0 \/ r \in refused
(* Someone known to have it isn't sent it again. *)
SettledStaysSettled == status = "queued" => settled \cap pending = {}
(* "failed" means nobody got it. A crash between sending and recording is the one exception. *)
FailedMeansNobody == status = "failed" /\ Quiet /\ crashes = 0 => \A r \in Rcpts : got[r] = 0
(* With one worker and no crash, everyone gets it at most once. *)
OnlyOnce == Cardinality(Workers) = 1 /\ crashes = 0 => \A r \in Rcpts : got[r] <= 1
(* It always ends one way or the other. *)
Ends == <>(status # "queued")
=============================================================================

package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.jobs@1: jobs, the workers that run them, and leases. Every method
// that starts long work anywhere in Rookery returns a JobRef, and watch is
// how a caller follows it, retries it or gives up on it. A caller sees its
// own jobs and the jobs on subjects it may view; administrators see all.
func jobsDef(b *Builder) {
	state := b.Enum(128, "JobState", "Where a job is. Readers treat values they don't know as running.",
		E(128, "queued", "Waiting for a worker or for its time."),
		E(129, "running", "A worker runs it."),
		E(130, "succeeded", "It ended well."),
		E(131, "failed", "It ended badly, after its last attempt."),
		E(132, "cancelled", "It was cancelled."))
	job := b.Struct(129, "Job", "A job.",
		F("id", JobId, "Its id."),
		F("kind", String, "What it does, such as apply."),
		O("subject", Uri, "What it works on."),
		F("state", state, "Where it is."),
		F("params", ValueMap, "Its parameters."),
		O("result", ValueT, "What it gave, once it succeeded."),
		O("failure", Failure, "Why it failed."),
		O("progress", Progress, "How far it is."),
		F("attempt", Uint, "Its attempt, from 1."),
		F("maxAttempts", Uint, "How many attempts it gets."),
		F("cancelRequested", Bool, "Whether someone asked it to stop."),
		F("logSize", Uint, "The seq of its last log item."),
		F("createdAt", Time, "When it was made."),
		F("createdBy", Principal, "Who made it."),
		O("runAt", Time, "When it may start, for a delayed job."),
		O("startedAt", Time, "When its attempt started."),
		O("finishedAt", Time, "When it ended."),
		O("parent", JobId, "The job that started it, such as a roll-out for each host's apply."))
	query := b.Struct(130, "JobQuery", "Which jobs, newest first.",
		F("kinds", List(String), "Only these kinds. Empty: all."),
		O("subject", Uri, "Only jobs on this subject."),
		F("states", List(state), "Only these states. Empty: all."),
		O("createdBy", Principal, "Only jobs this principal made."),
		O("parent", JobId, "Only the jobs this one started."),
		pageLimit, pageAfter)
	page := b.Struct(131, "JobPage", "A page of jobs.",
		F("jobs", List(job), "The jobs."),
		pageNext)
	watch := b.Struct(132, "WatchJob", "Following a job.",
		F("id", JobId, "The job."),
		F("log", Bool, "Also send its log."),
		O("after", Uint, "Send log items after this seq. Absent: the whole log."))
	event := b.Union(133, "JobEvent", "One event of a job being watched.",
		V("state", job, "The job as it is now. The first event, then one each time its state changes. The stream ends after a final state."),
		V("log", LogItem, "A log item."),
		V("progress", Progress, "How far it is."))
	logReq := b.Struct(134, "LogRequest", "A part of a job's log.",
		F("id", JobId, "The job."),
		O("after", Uint, "Items after this seq."),
		O("limit", Uint, "At most this many, up to 1000."))
	logPage := b.Struct(135, "LogPage", "A part of a job's log.",
		F("items", List(LogItem), "The items."),
		F("state", state, "The job's state when they were read."))
	enqueue := b.Struct(136, "Enqueue", "A job to start.",
		F("kind", String, "Its kind, one that a worker the caller may start for takes."),
		F("params", ValueMap, "Its parameters."),
		O("subject", Uri, "What it works on."),
		O("idempotencyKey", String, "Enqueueing again with the same key gives the first job."),
		O("runAt", Time, "Not before this time."),
		O("maxAttempts", Uint, "How many attempts it gets. 1 by default."))
	b.Service(0, "Jobs", "Jobs and how to follow them.").
		Method(0, "get", JobId, job, "One job.", idem, errs(notFound)).
		Method(1, "list", query, page, "The jobs the caller may see, newest first.", idem).
		Method(2, "watch", watch, Stream(event), "A job's state, then its log and progress as they come, until it ends or the caller ends the call.", errs(notFound)).
		Method(3, "log", logReq, logPage, "A part of a job's log after a seq.", idem, errs(notFound)).
		Method(4, "cancel", JobId, job, "Cancels a job: a queued one at once, a running one at its next check.", idem, errs(notFound, denied)).
		Method(5, "retry", JobId, JobRef, "Runs a failed or cancelled job again with the same parameters, as a new job.", errs(notFound, precondition, denied)).
		Method(6, "enqueue", enqueue, JobRef, "Starts a job of a kind a worker takes.", errs(invalid, denied))

	take := b.Struct(137, "TakeRequest", "Asking for work.",
		F("kinds", List(String), "The kinds the worker runs, which must be the caller's own."),
		F("worker", String, "The worker's name, for the record."),
		F("leaseMs", Uint, "How long the worker holds the job without reporting."),
		O("waitMs", Uint, "Wait this long for a job when none is queued."))
	claimed := b.Struct(138, "Claimed", "A job a worker took.",
		F("job", job, "The job."),
		F("fence", Uint, "Its fence. Every report names it."),
		F("leaseUntil", Time, "When the lease lapses without a report."))
	logLine := b.Struct(139, "LogLine", "A log line a worker writes.",
		F("level", LogLevel, "How much it matters."),
		F("text", String, "The line."),
		O("fields", ValueMap, "Structured data."))
	outcome := b.Union(140, "JobOutcome", "How a worker's attempt ended.",
		V("succeeded", ValueT, "It succeeded with this result."),
		V("failed", Failure, "It failed. The job is tried again while it has attempts left."))
	report := b.Struct(141, "JobReport", "What a worker says about a job it holds.",
		F("id", JobId, "The job."),
		F("fence", Uint, "The fence it was taken with."),
		F("log", List(logLine), "Log lines, in order."),
		O("progress", Progress, "How far it is."),
		O("outcome", outcome, "How it ended. Absent: it goes on, and the lease is renewed."))
	reported := b.Struct(142, "Reported", "What a worker learns from a report.",
		F("leaseUntil", Time, "When its lease now lapses."),
		F("cancelRequested", Bool, "Whether it should stop."))
	b.Service(1, "Workers", "Running jobs of one's own kinds, as a plugin's or an application's worker.").
		Method(20, "take", take, Opt(claimed), "Takes a queued job of the worker's kinds, waiting a little when there is none.").
		Method(21, "report", report, reported, "Writes log lines and progress for a job the worker holds, renews its lease, or ends it.", errs(aborted, notFound))

	leaseReq := b.Struct(143, "LeaseRequest", "A lease to take.",
		F("name", String, "Its name, in the caller's own namespace."),
		F("holder", String, "Who holds it, for the record."),
		F("ttlMs", Uint, "How long it lasts without a renewal."))
	lease := b.Struct(144, "Lease", "A held lease.",
		F("name", String, "Its name."),
		F("holder", String, "Who holds it."),
		F("fence", Uint, "Its fence, which goes up each time it is taken."),
		F("expiresAt", Time, "When it lapses."))
	renew := b.Struct(145, "LeaseRenew", "Extending a lease one holds.",
		F("name", String, "Its name."),
		F("fence", Uint, "The fence it was taken at."),
		F("ttlMs", Uint, "How long it lasts from now."))
	release := b.Struct(146, "LeaseRelease", "Giving a lease up.",
		F("name", String, "Its name."),
		F("fence", Uint, "The fence it was taken at."))
	leaseState := b.Struct(147, "LeaseState", "Who holds a lease.",
		F("name", String, "Its name."),
		O("lease", lease, "The lease. Absent: free."))
	b.Service(2, "Leases", "Leases with fences, for one worker at a time.").
		Method(30, "acquire", leaseReq, lease, "Takes a lease that is free or lapsed, with a new fence.", errs(aborted)).
		Method(31, "renew", renew, lease, "Extends a lease the caller holds at its fence.", errs(aborted)).
		Method(32, "release", release, Unit, "Gives up a lease the caller holds.", idem).
		Method(33, "inspect", String, leaseState, "Who holds a lease, at which fence, until when.", idem)
}

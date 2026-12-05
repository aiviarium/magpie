// The live documents' replica. magpie serve starts it on Bun, as a child process, and speaks Sparrow
// with it over the pipe binding on standard input and output: Go is the server and serves
// magpie.doctable, this process is the client and publishes magpie.replica.documents. It ends when
// the session ends. MAGPIE_DOC_TUNING may hold the replica's tuning as JSON, for tests.
import { makeSchema, Router, Session } from "@aiviarium/sparrow"
import { stdio } from "@aiviarium/sparrow/pipe"
import { documentsFacet, documentsHandlers } from "./documents/facet"
import type { Link } from "./link"

// Standard output is the protocol's: whatever else is printed goes to standard error, the server's log.
const stderr = (...a: unknown[]) => process.stderr.write(`${a.map(String).join(" ")}\n`)
console.log = console.info = console.debug = console.warn = console.error = stderr
process.on("uncaughtException", (e) => stderr("[replica] uncaught exception:", (e as Error)?.stack ?? e))
process.on("unhandledRejection", (e) => stderr("[replica] unhandled rejection:", (e as Error)?.stack ?? e))

const stopping = new AbortController()
let session!: Session
const link: Link = {
  call: (facet, method, input, opts) => session.call(facet, method, input, opts),
  stream: (facet, method, input, opts) => session.stream(facet, method, input, opts),
  session: () => session,
  stopping: stopping.signal,
  log: (level, message) => stderr(`[replica] ${level}: ${message}`),
}
const router = new Router()
router.add(documentsHandlers(link, JSON.parse(process.env.MAGPIE_DOC_TUNING || "{}")).handlers)
try {
  session = await Session.connect(stdio(), {
    schema: makeSchema("magpie-replica", "1.0.0", [documentsFacet(16)]),
    handlers: router,
    onGoAway: () => stopping.abort(),
    log: (m) => stderr(`[replica] ${m}`),
  })
  stderr(`[replica] ready (pid ${process.pid})`)
  await session.closed
} catch (e) {
  stderr("[replica] the session with magpie serve failed:", (e as Error)?.stack ?? e)
  process.exit(1)
}
process.exit(0)

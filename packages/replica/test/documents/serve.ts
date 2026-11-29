// A host with only the documents built-in, for platform/documents' integration test: it speaks Sparrow
// over the pipe binding on standard input and output, as the extension host does, and publishes only
// rookery.ext.documents. ROOKERY_DOC_TUNING may hold the replica's tuning as JSON.
import { makeSchema, Router, Session } from "@aiviarium/sparrow"
import { stdio } from "@aiviarium/sparrow/pipe"
import type { BuiltinLink } from "../../src/builtins"
import { documentsBuiltin } from "../../src/documents"

const stderr = (...a: unknown[]) => process.stderr.write(`${a.map(String).join(" ")}\n`)
console.log = console.info = console.debug = console.warn = console.error = stderr

const builtin = documentsBuiltin(JSON.parse(process.env.ROOKERY_DOC_TUNING || "{}"))
const stopping = new AbortController()
let session!: Session
const link: BuiltinLink = {
  call: (facet, method, input, opts) => session.call(facet, method, input, opts),
  stream: (facet, method, input, opts) => session.stream(facet, method, input, opts),
  session: () => session,
  stopping: stopping.signal,
  log: (level, message) => stderr(`[documents] ${level}: ${message}`),
}
const router = new Router()
router.add(builtin.handlers(link))
let next = 16
session = await Session.connect(stdio(), {
  schema: makeSchema(
    "rookery-documents-test",
    "1.0.0",
    builtin.facets(() => next++),
  ),
  handlers: router,
  onGoAway: () => stopping.abort(),
  log: (m) => stderr(`[host] ${m}`),
})
stderr("[host] ready")
await session.closed
process.exit(0)

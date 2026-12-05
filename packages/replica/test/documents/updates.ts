// Prints Yjs updates for platform/facets' documents test, which has no Yjs of its own: for each argument
// <clientID>:<text>, one line with the base64 of an update by that client that inserts a paragraph with
// the text at the start of the document. Such an update needs nothing before it, so it applies to any state.
import * as Y from "yjs"
import { FRAGMENT, insertBlocks, paragraph, text } from "../../src/documents/schema"

const lines: string[] = []
for (const arg of process.argv.slice(2)) {
  const i = arg.indexOf(":")
  const d = new Y.Doc()
  d.clientID = Number(arg.slice(0, i))
  insertBlocks(d.getXmlFragment(FRAGMENT), 0, [paragraph([text(arg.slice(i + 1))])])
  lines.push(Buffer.from(Y.encodeStateAsUpdate(d)).toString("base64"))
  d.destroy()
}
process.stdout.write(`${lines.join("\n")}\n`)

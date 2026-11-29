// The fixture's definition: a collection of notes, which are entities; a webhook that doubles a
// number; a setting; a type of connection with a secret; a nightly schedule; a kind of space. An
// upgrade runs migrateData, which marks every note with the version it came from.
import {
  collection,
  connection,
  data,
  definePlugin,
  type MigrateData,
  schedule,
  scopes,
  t,
  ui,
} from "@rookery/sdk"

export default definePlugin({
  collections: [
    collection("notes", t.struct({ text: data(t.string, { search: true }) }), {
      trash: true,
      entity: { scheme: "fixture.note", title: "text" },
    }),
  ],
  webhooks: [{ name: "push", job: "fixture.double", verify: { scheme: "none" } }],
  settings: t.struct({
    greeting: scopes(ui(t.string, { label: "Greeting", default: "Hello" }), ["global", "user"]),
    loud: ui(t.bool, { label: "Loud", default: false }),
  }),
  connections: [
    connection("remote", {
      label: "Remote notes",
      config: t.struct({
        host: ui(t.string, { label: "Host" }),
        token: ui(t.string, { label: "Token", secret: true }),
      }),
      scopes: ["global", "user"],
    }),
  ],
  schedules: [schedule("nightly", { job: "fixture.double", cron: "0 3 * * *", params: { n: 1 } })],
  spaceKinds: [{ id: "board", label: "Board" }],
})

export const migrateData: MigrateData = async (tx, from) => {
  await tx.purgeTrash("notes")
  for await (const row of tx.each("notes"))
    await tx.update("notes", row.id, { text: `${String(row.text)} (from ${from})` })
}

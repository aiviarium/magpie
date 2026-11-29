// The fixture's definition: a collection of notes and a webhook that doubles a number.
import { collection, data, definePlugin, t } from "@rookery/sdk"

export default definePlugin({
  collections: [collection("notes", t.struct({ text: data(t.string, { search: true }) }), { trash: true })],
  webhooks: [{ name: "push", job: "fixture.double", verify: { scheme: "none" } }],
})

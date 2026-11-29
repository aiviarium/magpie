// The fixture's server half: a facet with a method, an admin method and calls back into
// rookery.storage, the plugin's own state, rookery.data, its collection of notes, and the read-only
// rookery.hosts; a facet with a stream; and a job kind.
import { defineServer, t } from "@rookery/sdk"

export default defineServer((rk) => {
  rk.facet("", (f) => {
    f.method(
      "greet",
      {
        input: t.struct({ name: t.string }),
        output: t.struct({ greeting: t.string, as: t.optional(t.string), from: t.string }),
      },
      (ctx, { name }) => ({ greeting: `Hello, ${name}`, as: ctx.user, from: rk.id }),
    )
    f.method(
      "remember",
      { input: t.struct({ value: t.string }), output: t.struct({ stored: t.value }) },
      async (_, { value }) => {
        await rk.storage.set("last", value)
        return { stored: await rk.storage.get("last") }
      },
    )
    f.method(
      "note",
      {
        input: t.struct({ text: t.string }),
        output: t.struct({ id: t.string, found: t.int, count: t.int, text: t.string, rev: t.int }),
      },
      async (ctx, { text }) => {
        const row = await ctx.data.notes.insert({ text })
        const found = await ctx.data.notes.find({ where: { text }, limit: 10 })
        const count = await ctx.data.notes.count({})
        const changed = await ctx.data.notes.update(row.id, { text: `${text}!` }, { ifRev: row.rev })
        return { id: row.id, found: found.rows.length, count, text: String(changed.text), rev: changed.rev }
      },
    )
    f.method(
      "hosts",
      { input: t.unit, output: t.struct({ names: t.list(t.string), first: t.optional(t.string) }) },
      async (ctx) => {
        const page = await ctx.api.hosts.list({ types: [], states: [], labels: {} })
        const names = page.hosts.map((h) => h.name)
        const first = names[0] ? (await ctx.api.hosts.getByName(names[0])).name : undefined
        return { names, first }
      },
    )
    f.method("wipe", { level: "manage", input: t.unit, output: t.struct({ wiped: t.bool }) }, () => ({
      wiped: true,
    }))
  })
  rk.facet("ticker", (f) =>
    f.stream("count", { input: t.struct({ to: t.int }), output: t.int }, async function* (_, { to }) {
      for (let i = 1; i <= to; i++) yield i
    }),
  )
  rk.jobs.handle("fixture.double", async (job, { n }) => {
    await job.progress(1, 1, "doubled")
    await rk.storage.set("doubled", Number(n) * 2)
    return { doubled: Number(n) * 2, attempt: job.attempt }
  })
})

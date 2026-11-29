// The fixture's host half: a unary method, an admin method, a streaming service, a job, and calls back
// into rookery.storage, the plugin's own state, and rookery.data, its collection of notes.
import { definePlugin, z } from "@rookery/sdk"

export default definePlugin((rookery) => {
  rookery.rpc.handle("greet", {
    level: "own",
    params: z.object({ name: z.string() }),
    run: (ctx, { name }) => ({ greeting: `Hello, ${name}`, as: ctx.principal.id, from: rookery.id }),
  })
  rookery.rpc.handle("remember", {
    level: "own",
    params: z.object({ value: z.string() }),
    run: async (_, { value }) => {
      await rookery.storage.set("last", value)
      return { stored: await rookery.storage.get("last") }
    },
  })
  rookery.rpc.handle("note", {
    level: "own",
    params: z.object({ text: z.string() }),
    run: async (ctx, { text }) => {
      const row = await ctx.data.notes.insert({ text })
      const found = await ctx.data.notes.find({ where: { text }, limit: 10 })
      const count = await ctx.data.notes.count({})
      const changed = await ctx.data.notes.update(row.id, { text: `${text}!` }, { rev: row.rev })
      return { id: row.id, found: found.rows.length, count, text: changed.text, rev: changed.rev }
    },
  })
  rookery.rpc.handle("wipe", { level: "admin", run: () => ({ wiped: true }) })
  rookery.services.provide(
    {
      name: "ticker",
      methods: { count: { stream: true, params: z.object({ to: z.number() }), result: z.number() } },
    },
    {
      count: async function* (_ctx: unknown, { to }: { to: number }) {
        for (let i = 1; i <= to; i++) yield i
      },
    },
  )
  rookery.jobs.handle("fixture.double", {
    params: z.object({ n: z.number() }),
    run: async (job, { n }) => {
      await job.progress(1, 1, "doubled")
      await rookery.storage.set("doubled", n * 2)
      return { doubled: n * 2, attempt: job.attempt }
    },
  })
})

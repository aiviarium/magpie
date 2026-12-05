// The fixture's server half: a facet with a method, an admin method and a call back into the
// read-only rookery.hosts; a facet with a stream; and a job kind.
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
    return { doubled: Number(n) * 2, attempt: job.attempt }
  })
})

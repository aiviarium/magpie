// The fixture's client half, which Rookery builds into one signed ES module.
import { defineClient } from "@rookery/sdk/client"

export default defineClient((rookery) => {
  void rookery
})

// Package plugins installs and runs plugins: it reads a plugin's
// manifest (plugin.json), evaluates its definition (plugin.ts) in the
// sandbox, keeps one record per installed plugin with the definition it
// was installed with, installs what its definition declares (collections,
// SQL, webhooks, settings, connection types, schedules) through the parts
// that own them, activates its server half in the extension
// host, publishes the facets that half builds on node rookery as
// rookery.p.<plugin>[.<name>], runs the job kinds it registers, and signs
// its client half as a web module the hub serves (Web Profile 9.4, 9.5).
package plugins

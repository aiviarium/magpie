package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// Libraries: definitions that a few interfaces share, with the same IDs in
// each. Like the core library, an interface carries only what it reaches.
//
//	512-543  provisioning: rookery.provisioner, rookery.provisioners, rookery.machines
//	544-559  invites: rookery.hosts, rookery.mesh
//	560-575  host types: rookery.hosts, rookery.profiles, rookery.machines
//	576-607  plugin definitions: rookery.plugins, rookery.plugin

var (
	machineState = Named(521)
	provState    = Named(522)
	provDetail   = Named(523)
	provHealth   = Named(524)

	invite     = Named(544)
	inviteKind = Named(545)

	hostType = Named(560)

	pluginDefinition = Named(576)
)

func provisioningLib(b *Builder) {
	b.Library(func() {
		b.Enum(521, "MachineState", "What a machine is doing. Readers treat values they don't know as unknown.",
			E(524, "pending", "Being made, or changing."),
			E(525, "running", "Made and running."),
			E(526, "stopped", "Made and stopped."),
			E(527, "failed", "It exists but is broken."),
			E(528, "gone", "It no longer exists."),
			E(529, "unknown", "The engine could not say."))
		b.Enum(522, "ProvisionerState", "Whether a provisioner can be used now.",
			E(530, "ready", "It answers and can make machines."),
			E(531, "degraded", "It answers but something is wrong; see the message."),
			E(532, "unreachable", "Its engine does not answer."))
		b.Struct(523, "Detail", "A labelled value for people, such as a pool and how full it is.",
			F("label", String, "The label."),
			F("value", String, "The value."))
		b.Struct(524, "Health", "Whether a provisioner can be used now.",
			F("state", provState, "Whether it can be used."),
			O("message", String, "Why, when it is not ready."),
			F("details", List(provDetail), "What it says of its engine."))
	})
}

func invitesLib(b *Builder) {
	b.Library(func() {
		b.Struct(544, "Invite", "A one-time credential that lets a machine join the mesh. Its token is shown once.",
			F("id", UUID, "Its id, to revoke it by."),
			F("kind", inviteKind, "Who it is for."),
			F("token", String, "The invite itself, for rookery mesh join or rookery host join. A secret."),
			F("expiresAt", Time, "When it stops working."),
			F("uses", Uint, "How many times it can still be used."))
		b.Enum(545, "InviteKind", "Who an invite is for.",
			E(544, "person", "A person's machine, which gets a user certificate."),
			E(545, "host", "A host, which gets a host certificate and a link to the hub."))
	})
}

func hostTypesLib(b *Builder) {
	b.Library(func() {
		b.Enum(560, "HostType", "What Rookery does with a host. Readers handle values they don't know.",
			E(560, "managed", "rookeryd and box: sessions, files, units, logs, actions and secrets."),
			E(561, "nest", "Also applying, roll-outs and plugin features, such as engines that host machines."),
			E(562, "workstation", "The whole profile: accounts, the desktop and what plugins install."))
	})
}

// pluginDefinitionLib is what a plugin's plugin.ts evaluates to: the
// typed contributions Rookery stores at install. The types a plugin brings
// are Sparrow facet documents (core 6.5) inside it, never a schema of
// Rookery's own.
func pluginDefinitionLib(b *Builder) {
	b.Library(func() {
		hostTypesLib(b)
		feature := Named(577)
		offer := Named(578)
		port := Named(587)
		service := Named(588)
		ifaceDoc := Named(589)
		// What the platform kept for plugins is gone: collections, their
		// rows' types, settings, webhooks, connections, schedules, kinds of
		// space and migrateData. The fields stay as tombstones, so that
		// definitions stored before still decode; the interfaces that
		// carried their types retire them (retirePlatformParts).
		b.Struct(576, "PluginDefinition", "What a plugin contributes, as its plugin.ts evaluates in the sandbox.",
			F("features", List(feature), "The host features it brings."),
			Gone("collections", List(Bytes), "Removed: Rookery keeps no collections for plugins."),
			Gone("webhooks", List(Bytes), "Removed: webhooks are gone."),
			Gone("types", Bytes, "Removed: the types of its collections and settings."),
			F("migrates", Bool, "Whether plugin.ts exports migrate, which carries a feature's config values from an earlier version to this one."),
			Gone("settings", String, "Removed: Rookery keeps no settings for plugins."),
			Gone("connections", List(Bytes), "Removed: connections are gone."),
			Gone("schedules", List(Bytes), "Removed: schedules are gone."),
			Gone("spaceKinds", List(Bytes), "Removed: Rookery keeps no spaces."),
			Gone("migratesData", Bool, "Removed: an upgrade runs no migrateData."),
			O("interfaces", List(ifaceDoc), "Sparrow interface documents that its features' services implement. They go to a host with each feature that has a service, and the host's node brings them to the hub, so the hub accepts the services' implements claims."))
		b.Struct(577, "FeatureDefinition", "A host feature: what an apply installs and runs on a host that lists it, and the actions it brings.",
			F("id", String, "Its id within the plugin, such as engine: lowercase letters, digits, - and _."),
			F("label", String, "Its name for people."),
			O("description", String, "What it does."),
			F("hostTypes", List(hostType), "The host types a profile may list it on."),
			F("requires", List(String), "Features a profile lists before it, as plugin/feature."),
			F("packages", List(String), "Ubuntu packages the apply installs."),
			O("tasks", String, "The Ansible tasks the apply runs, a file in the plugin's folder."),
			O("script", String, "The script its actions run, a file in the plugin's folder, with the action's name as its first argument."),
			F("units", List(String), "The systemd units it runs."),
			O("guide", String, "A guide for agents the apply installs, a file or a Jinja template in the plugin's folder."),
			F("offers", List(offer), "The provisioner types a nest offers once the feature is applied."),
			F("facet", Bytes, "Its Sparrow facet document: the struct type Config, which a profile's value of the feature is, and its actions as methods of the service Actions. Fields carry rookery.ui.* annotations; methods rookery.ui.label, rookery.confirm, rookery.account and rookery.extends."),
			O("ports", List(port), "The ports on the host's loopback its services listen on, which callers with use on the host may reach through Network.connect."),
			O("recommended", List(hostType), "The host types it is on by default for, in a new profile: some of hostTypes."),
			Gone("terminalProfiles", List(String), "Removed: terminal profiles for screen trees."),
			O("service", service, "A program rookeryd keeps running on a host where the feature is applied. It speaks Sparrow on its standard input and output, and rookeryd publishes its facets under the host's node."))
		b.Struct(588, "ServiceDefinition", "A feature's service: a program rookeryd starts as an account, restarts when it ends, and stops when the feature is no longer applied. It is the Sparrow client on its standard input and output.",
			F("command", List(String), "The program and its arguments. The program is an absolute path, or a name looked up on the account's PATH."),
			O("account", String, "The account it runs as: agent (the default) or root."),
			F("facets", List(String), "The facets of its Hello that rookeryd publishes, by name: lowercase letters, digits, - and _. Each is published as host.<id>.svc.<plugin>.<feature>.<name>, and calls reach it with the caller's principal, groups and context as the hub set them."))
		b.Struct(589, "InterfaceDocument", "A Sparrow interface document a plugin brings.",
			F("file", String, "Its file in the plugin's folder: the document in Sparrow's canonical CBOR encoding."),
			O("document", Bytes, "The document, read from file when the plugin is evaluated."))
		b.Struct(578, "Offer", "A provisioner type a feature offers.",
			F("type", String, "Its name within the plugin, such as vm: the provisioner type is plugin/type."),
			F("label", String, "Its name for people."),
			O("description", String, "What it makes."))
		b.Struct(587, "PortDefinition", "A port on the host's loopback a feature's service listens on.",
			F("port", Uint, "The port, from 1 to 65535."),
			F("name", String, "Its name within the feature, such as rdp: lowercase letters, digits and -."),
			F("label", String, "Its name for people."),
			O("protocol", String, "What it speaks, for clients to pick a program: rdp, vnc, http or tcp. tcp when absent."))
	})
}

// retirePlatformParts retires the types of the platform's parts that a
// plugin definition no longer declares, in the interfaces that carried
// them: rookery.plugins and rookery.plugin.
func retirePlatformParts(b *Builder) {
	b.Retire(SpaceType, 579, 580, 581, 582, 583, 584, 585, 586)
}

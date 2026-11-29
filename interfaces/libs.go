package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// Libraries: definitions that a few interfaces share, with the same IDs in
// each. Like the core library, an interface carries only what it reaches.
//
//	512-543  provisioning: rookery.provisioner, rookery.provisioners, rookery.resources
//	544-559  invites: rookery.hosts, rookery.mesh
//	560-575  host types: rookery.hosts, rookery.profiles, rookery.resources
//	576-607  plugin definitions: rookery.plugins, rookery.plugin

var (
	provDescription = Named(512)
	provKind        = Named(513)
	provCapability  = Named(514)
	provSpec        = Named(515)
	provSecretDecl  = Named(516)
	provCollection  = Named(517)
	provPlan        = Named(518)
	provPlanStep    = Named(519)
	provPlanAction  = Named(520)
	resourceState   = Named(521)
	provState       = Named(522)
	provDetail      = Named(523)
	provHealth      = Named(524)
	provItems       = Named(525)
	provItem        = Named(526)

	invite     = Named(544)
	inviteKind = Named(545)

	hostType = Named(560)

	pluginDefinition = Named(576)
)

func provisioningLib(b *Builder) {
	b.Library(func() {
		b.Struct(512, "ProvisionerDescription", "What a provisioner is and what it makes: its settings, its secrets, its kinds and its actions.",
			F("type", String, "The engine, such as incus or docker."),
			F("label", String, "Its name for people."),
			O("description", String, "What it does."),
			O("version", String, "The version of the provisioner."),
			F("settings", List(Argument), "Its own settings, such as the server to reach. Every call carries their values."),
			F("secrets", List(provSecretDecl), "The secrets it needs, such as an API token."),
			F("kinds", List(provKind), "What it makes, such as machine or compose-project."),
			F("actions", List(ActionInfo), "Its own actions, such as listing images."),
			F("collections", List(provCollection), "Lists of things it holds, such as storage pools, whose items have actions."))
		b.Struct(513, "KindInfo", "One kind of thing a provisioner makes.",
			F("kind", String, "Its name. machine is a host's machine; any other name is the provisioner's own."),
			F("label", String, "Its name for people."),
			O("description", String, "What it is."),
			F("arguments", List(Argument), "What making one takes, such as cpus or image."),
			F("capabilities", List(provCapability), "What it supports beyond create, status and destroy."),
			O("spec", provSpec, "The specification it takes as text, when it takes one."),
			F("actions", List(ActionInfo), "Actions on one resource of this kind."))
		b.Enum(514, "Capability", "Something a kind supports beyond create, status and destroy. Readers ignore values they don't know.",
			E(512, "power", "setPower starts and stops it."),
			E(513, "change", "change applies new arguments or a new specification in place."),
			E(514, "exec", "exec runs a command in it."),
			E(515, "logs", "logs gives its console or its log."),
			E(516, "endpoints", "It reports endpoints that can be dialed."),
			E(517, "bootstrap", "bootstrap pushes the rookery binary into it through the engine and runs a join."),
			E(518, "seed", "create takes a cloud-init seed."))
		b.Struct(515, "SpecInfo", "The specification a kind takes as text.",
			F("format", String, "Its format, such as compose or yaml."),
			F("label", String, "Its name for people."),
			O("example", String, "An example to start from."))
		b.Struct(516, "SecretDecl", "A secret a provisioner needs.",
			F("name", String, "Its name, as a key of Config.secrets."),
			F("label", String, "Its name for people."),
			O("description", String, "What it is and where to get it."),
			F("required", Bool, "Whether the provisioner works without it."))
		b.Struct(517, "CollectionDecl", "A list of things a provisioner holds, such as its storage pools.",
			F("id", String, "Its id."),
			F("label", String, "Its name for people."),
			F("key", List(String), "The arguments that name one item, such as [pool, volume]."),
			F("columns", List(String), "The columns its items have."),
			F("actions", List(String), "Names of the provisioner's actions that act on one item. The item's key fills their arguments."),
			O("within", String, "The collection whose items hold these, such as pools for volumes."))
		b.Struct(518, "Plan", "What making or changing a resource would do, without doing it.",
			F("ready", Bool, "Whether it can be done as asked."),
			F("problems", List(Problem), "What stops it, by argument."),
			F("steps", List(provPlanStep), "What would happen, in order."))
		b.Struct(519, "PlanStep", "One step of a plan.",
			F("action", provPlanAction, "What happens."),
			F("what", String, "To what, such as instance studio-2 or volume data."),
			O("detail", String, "More about it, such as the image."))
		b.Enum(520, "PlanAction", "What a step of a plan does.",
			E(519, "create", "Makes it."),
			E(520, "change", "Changes it in place."),
			E(521, "replace", "Destroys it and makes it anew."),
			E(522, "destroy", "Destroys it."),
			E(523, "keep", "Leaves it as it is."))
		b.Enum(521, "ResourceState", "What a resource is doing. Readers treat values they don't know as unknown.",
			E(524, "pending", "Being made, or changing."),
			E(525, "running", "Made and running."),
			E(526, "stopped", "Made and stopped."),
			E(527, "failed", "It exists but is broken."),
			E(528, "gone", "It no longer exists."),
			E(529, "unknown", "The engine could not say."))
		b.Enum(522, "ProvisionerState", "Whether a provisioner can be used now.",
			E(530, "ready", "It answers and can make things."),
			E(531, "degraded", "It answers but something is wrong; see the message."),
			E(532, "unreachable", "Its engine does not answer."),
			E(533, "misconfigured", "A setting or secret it needs is missing or wrong."))
		b.Struct(523, "Detail", "A labelled value for people, such as a pool and how full it is.",
			F("label", String, "The label."),
			F("value", String, "The value."))
		b.Struct(524, "Health", "Whether a provisioner can be used now, and the values its arguments take there.",
			F("state", provState, "Whether it can be used."),
			O("message", String, "Why, when it is not ready."),
			F("details", List(provDetail), "What it says of its engine."),
			F("choices", Map(String, List(ValueT)), "The values each argument takes on this engine, such as the images there."))
		b.Struct(525, "CollectionItems", "The items of one collection.",
			F("collection", String, "The collection's id."),
			F("items", List(provItem), "Its items."))
		b.Struct(526, "CollectionItem", "One item of a collection.",
			F("name", String, "Its name."),
			F("key", Map(String, String), "The value of each part of the collection's key."),
			F("columns", ValueMap, "Its values, by column."),
			F("unavailable", Map(String, String), "Actions that cannot run on it, each with why not."))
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
			E(561, "node", "Also applying, roll-outs and plugin features, such as engines that host machines."),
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
		collection := Named(579)
		scope := Named(580)
		webhook := Named(581)
		verify := Named(582)
		connType := Named(583)
		sched := Named(584)
		spaceKind := Named(585)
		entity := Named(586)
		b.Struct(576, "PluginDefinition", "What a plugin contributes, as its plugin.ts evaluates in the sandbox.",
			F("features", List(feature), "The host features it brings."),
			F("collections", List(collection), "The collections of rows it keeps."),
			F("webhooks", List(webhook), "The webhooks it takes deliveries on."),
			O("types", Bytes, "Its own types, such as its collections' rows: a Sparrow facet document holding them."),
			F("migrates", Bool, "Whether plugin.ts exports migrate, which carries a feature's config values from an earlier version to this one."),
			O("settings", String, "The struct type in types whose fields are its settings. Fields carry rookery.ui.* annotations, and rookery.settings.scopes (global, space, user) where a value may be set; without it, all three."),
			F("connections", List(connType), "The types of connection it brings."),
			F("schedules", List(sched), "The schedules it starts jobs on."),
			F("spaceKinds", List(spaceKind), "The kinds of space it brings."),
			F("migratesData", Bool, "Whether plugin.ts exports migrateData, which an upgrade runs on its collections before it applies the new ones."))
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
			F("offers", List(offer), "The provisioner types a node offers once the feature is applied."),
			F("facet", Bytes, "Its Sparrow facet document: the struct type Config, which a profile's value of the feature is, and its actions as methods of the service Actions. Fields carry rookery.ui.* annotations; methods rookery.ui.label, rookery.confirm, rookery.account and rookery.extends."))
		b.Struct(578, "Offer", "A provisioner type a feature offers.",
			F("type", String, "Its name within the plugin, such as vm: the provisioner type is plugin/type."),
			F("label", String, "Its name for people."),
			O("description", String, "What it makes."))
		b.Struct(579, "CollectionDefinition", "A collection of rows a plugin keeps.",
			F("name", String, "Its name within the plugin."),
			F("row", String, "The struct type in types its rows are values of. Fields' rookery.data.* annotations (search, index, unique) say how they are kept."),
			F("scope", scope, "Whom its rows belong to."),
			F("history", Bool, "Whether earlier versions of a row are kept."),
			F("trash", Bool, "Whether a deleted row goes to the trash first."),
			O("entity", entity, "Its rows are entities, which rookery.entities indexes."))
		b.Enum(580, "CollectionScope", "Whom a collection's rows belong to.",
			E(576, "space", "A space."),
			E(577, "user", "The person who wrote them."),
			E(578, "global", "Everyone, with grants on the rows."))
		b.Struct(581, "WebhookDefinition", "A webhook: each delivery enqueues a job of the plugin.",
			F("name", String, "Its name within the plugin; it is served at /hooks/<plugin>/<name>."),
			F("job", String, "The kind of job each delivery enqueues, <plugin>.<name>."),
			F("verify", verify, "How a delivery is checked."),
			O("maxBytes", Uint, "The largest body it takes."))
		b.Struct(582, "WebhookVerify", "How a webhook checks a delivery.",
			F("scheme", String, "none, github, stripe, slack, standard or hmac."),
			O("algorithm", String, "hmac: sha256 (the default), sha1 or sha512."),
			O("header", String, "The header with the signature or the token."),
			O("prefix", String, "hmac: text before the signature, such as sha256=."),
			O("encoding", String, "hmac: hex (the default) or base64."),
			O("timestampHeader", String, "hmac: a header with a unix timestamp, signed with the body."),
			O("deliveryHeader", String, "A header with the delivery's id, told to the job."),
			O("toleranceSecs", Uint, "How old a timestamp may be, in seconds."))
		b.Struct(583, "ConnectionTypeDefinition", "A type of connection, <plugin>.<name>.",
			F("name", String, "Its name within the plugin."),
			F("label", String, "Its name for people."),
			F("config", String, "The struct type in types a connection's config is. Fields with rookery.ui.secret are its secrets: they are sent apart, sealed, and reach only the plugin."),
			F("scopes", List(String), "Where a connection may be made: global, space or user. Empty: all."),
			F("testable", Bool, "Whether the plugin's server half tests a connection."))
		b.Struct(584, "ScheduleDefinition", "A schedule that starts a job of the plugin.",
			F("name", String, "Its name within the plugin."),
			F("job", String, "The kind of job it starts, <plugin>.<name>."),
			O("cron", String, "A cron expression; this or everySecs."),
			O("everySecs", Uint, "Every so many seconds."),
			O("timezone", String, "The time zone cron is read in. UTC when absent."),
			O("missed", String, "What to do about runs missed while the server was down: skip (the default) or once."),
			F("params", ValueMap, "The job's parameters."),
			O("enabled", Bool, "Whether it starts out on. True when absent."))
		b.Struct(585, "SpaceKindDefinition", "A kind of space.",
			F("id", String, "Its id within the plugin."),
			F("label", String, "Its name for people."),
			O("description", String, "What it is for."))
		b.Struct(586, "EntityDefinition", "How a collection's rows are entities: a URI <scheme>://<row id> and the fields that describe it.",
			F("scheme", String, "The URI scheme, <plugin> or <plugin>.<name>."),
			F("title", String, "The field that is its title."),
			O("subtitle", String, "The field that is its subtitle."),
			O("icon", String, "An icon name."),
			O("parent", String, "The field that holds its parent's URI."))
	})
}

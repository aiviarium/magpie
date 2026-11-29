package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// Libraries: definitions that a few interfaces share, with the same IDs in
// each. Like the core library, an interface carries only what it reaches.
//
//	512-543  provisioning: rookery.provisioner, rookery.provisioners, rookery.resources
//	544-559  invites: rookery.hosts, rookery.mesh
//	560-575  host types: rookery.hosts, rookery.profiles, rookery.resources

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

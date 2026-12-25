// Package naming gives a new conversation its name: three lowercase words
// drawn from three word lists held in this file, chosen once at creation and
// stored in meta.Title like any other title.
//
// It exists because every untitled conversation used to arrive as "general",
// and a list of six of them is six identical rows until a message lands and
// the row tacks the transcript behind the name. A generated name is the cheap
// answer: three words cost nothing, never change, and are enough to say "the
// otter lantern bridge one" out loud.
//
// The words come from lists in the repository — readable, editable, counted
// below — not from a file read at runtime, a model call or a network. The
// draw runs on crypto/rand, the same entropy internal/store's NewID reads: a
// generator seeded from the clock hands the same name to the first
// conversation of every process start, which reads as working until two
// conversations in one list are indistinguishable.
//
// A duplicate name is legal. The id is the key, the UI opens by id, and the
// name is a label — nothing looks a conversation up by it — so Name draws
// once and accepts what comes back rather than looping over the space
// hunting for an unused name.
package naming

import (
	"crypto/rand"
	"strings"
)

// The three lists. Each word is one lowercase ASCII token; the count in each
// header is the whole of the list, so the size of the name space is stated
// rather than guessed: 96 x 96 x 96 = 884,736 names, and two chats drawn at
// random share one in 884,736.
//
// TestNameShape asserts these counts, so an edit that adds or drops a word
// says so by failing there — update the counts here with it. A list runs to
// at most 65,536 words (see pick); order is irrelevant, duplicates within a
// list just weight a word and shrink the space.

// creatures is list one: 96 animals.
var creatures = []string{
	"adder", "albatross", "badger", "bat", "bear", "beaver", "bee", "beetle",
	"bison", "boar", "bobcat", "stork", "swan", "swift", "heron", "egret",
	"crane", "crow", "raven", "magpie", "jay", "falcon", "hawk", "eagle",
	"osprey", "kite", "owl", "koala", "wombat", "wallaby", "dingo", "ferret",
	"weasel", "otter", "marten", "stoat", "mink", "fox", "wolf", "lynx",
	"puma", "jaguar", "leopard", "cheetah", "hyena", "jackal", "coyote", "hare",
	"rabbit", "hamster", "vole", "mole", "shrew", "squirrel", "chipmunk", "hedgehog",
	"armadillo", "sloth", "anteater", "pangolin", "locust", "mantis", "cricket", "moth",
	"monarch", "dragonfly", "mayfly", "cicada", "ladybird", "wasp", "hornet", "bumblebee",
	"salmon", "trout", "perch", "pike", "carp", "minnow", "cod", "sole",
	"flounder", "sturgeon", "anchovy", "sardine", "mackerel", "tuna", "marlin", "swordfish",
	"walrus", "seal", "narwhal", "manatee", "dugong", "orca", "dolphin", "porpoise",
}

// objects is list two: 96 things a workshop, a ship or a kitchen holds.
var objects = []string{
	"lantern", "anchor", "anvil", "arrow", "axle", "barrel", "basket", "beacon",
	"bell", "blade", "block", "bolt", "book", "bottle", "broom", "bucket",
	"buckle", "buoy", "candle", "carafe", "carriage", "chisel", "clock", "coffer",
	"compass", "copper", "cradle", "crank", "crate", "crown", "crystal", "dart",
	"dredge", "drum", "easel", "engine", "ferry", "file", "flask", "fleece",
	"flute", "forge", "frame", "furnace", "gauge", "girdle", "globe", "grate",
	"grindstone", "gutter", "harness", "hatchet", "hearth", "hinge", "hourglass", "impeller",
	"javelin", "journal", "keystone", "kettle", "key", "knife", "ladder", "lamp",
	"latch", "ledger", "lever", "loom", "magnet", "mallet", "map", "mast",
	"millstone", "mirror", "mortar", "needle", "net", "oar", "oilcan", "organ",
	"ornament", "palette", "paper", "pedal", "pestle", "piano", "picture", "pinion",
	"plank", "plough", "pointer", "pot", "pulley", "quill", "raft", "razor",
}

// places is list three: 96 stretches of land and water.
var places = []string{
	"harbour", "meadow", "thicket", "glen", "ridge", "delta", "cavern", "dune",
	"field", "grove", "hollow", "inlet", "marsh", "moor", "notch", "plaza",
	"quarry", "reef", "spring", "tundra", "valley", "volcano", "alcove", "atoll",
	"bluff", "butte", "canyon", "cave", "cliff", "coast", "common", "cove",
	"crest", "crag", "dale", "desert", "estuary", "falls", "fen", "fiord",
	"forest", "glade", "gorge", "grassland", "heath", "hill", "holm", "isle",
	"lake", "lawn", "mesa", "mire", "mount", "narrows", "oasis", "ocean",
	"pond", "prairie", "quay", "rapids", "ravine", "river", "rock", "sandbar",
	"savanna", "shelf", "shore", "slope", "swamp", "tarn", "tidelands", "trail",
	"vault", "waterfall", "wetland", "wood", "wold", "bay", "barrens", "bog",
	"causeway", "channel", "crater", "dell", "esker", "flats", "gap", "hammock",
	"icefield", "jungle", "knoll", "lagoon", "mere", "nook", "orchard", "pass",
}

// Name returns one conversation name: a creature, an object and a place,
// single-space separated, lowercase — "otter lantern bridge", say, except the
// lists decide, and every call draws afresh.
func Name() string {
	return nameFrom(creatures, objects, places)
}

// nameFrom draws one word from each list in order and joins them with single
// spaces. It is the whole of generation and it is deliberately dumb: one draw
// per slot, no look at what has been named before, no second try. A repeated
// name is a repeated name, and that is allowed — only the one-word lists in
// TestRepeatsAreAcceptedNotSearchedAway make a repeat likely, and on purpose.
func nameFrom(lists ...[]string) string {
	words := make([]string, len(lists))
	for i, list := range lists {
		words[i] = pick(list)
	}
	return strings.Join(words, " ")
}

// pick draws one entry from a list, uniformly.
//
// The draw is a uint16 from crypto/rand reduced by rejection: bytes above the
// largest multiple of n a uint16 can hold are thrown away and redrawn, so
// every word has exactly the same chance instead of being biased by a
// modulus, which is the same reasoning behind store.randID taking five bits
// per character. The rejection loop redraws a random number, never a name —
// it is not a hunt for an unused one and terminates with probability 1 on
// the first or a later draw.
func pick(words []string) string {
	n := len(words)
	if n == 0 {
		// A list edited down to nothing is a programming mistake, not a
		// runtime condition to paper over.
		panic("naming: empty word list")
	}
	if n > 1<<16 {
		panic("naming: word list too long for a uint16 draw")
	}
	limit := uint32(1<<16) - uint32(1<<16)%uint32(n)
	buf := make([]byte, 2)
	for {
		// crypto/rand.Read is documented never to fail; a failure means the
		// platform entropy source is broken, which no caller can handle
		// better than a panic — the same call store.randID makes.
		if _, err := rand.Read(buf); err != nil {
			panic("naming: no entropy: " + err.Error())
		}
		v := uint32(buf[0])<<8 | uint32(buf[1])
		if v < limit {
			return words[v%uint32(n)]
		}
	}
}

package boshinventory

// ReadOnlyGenesis is the NAME=value entry that the inventory puts in the
// environment of every genesis it runs, since it runs genesis only to
// read. The busy checks of the director and vault verbs let a genesis that
// carries it run on beside a build of the same env, because it changes
// nothing there, and they still count every genesis without it.
const ReadOnlyGenesis = "OCFP_GENESIS_READ_ONLY=1"

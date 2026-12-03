package boshinventory

// ReadOnlyGenesis is the NAME=value entry that the inventory puts in the
// environment of every genesis it runs, since it runs genesis only to
// read. The mgmt director verb's busy check lets a genesis that carries it
// run on beside a build of the same env, because it changes nothing there,
// and still counts every genesis without it.
const ReadOnlyGenesis = "OCFP_GENESIS_READ_ONLY=1"

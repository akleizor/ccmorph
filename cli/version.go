package cli

// Version is the release this binary is: the one place it is written. The
// Makefile, install.sh and the release guards read this line; a launch's
// _CCMORPH_VERSION, when a caller exported one, wins (a test runs an older
// tree beside a newer one).
const Version = "0.5.45"

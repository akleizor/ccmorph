package cli

// pollFd mirrors struct pollfd (int fd; short events; short revents): the
// same layout and event bits on Darwin, FreeBSD and Linux.
type pollFd struct {
	fd      int32
	events  int16
	revents int16
}

const (
	pollIn   = 0x1
	pollErr  = 0x8
	pollHup  = 0x10
	pollNval = 0x20
)

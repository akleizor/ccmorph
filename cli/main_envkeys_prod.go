//go:build !ccmorph_test_harness

package cli

func (cliDispatcher) dispatchEnvKeys(string, []string) (int, bool) {
	return 0, false
}

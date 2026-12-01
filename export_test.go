package sssftp

// SetHomeCheckedHook makes the server call f when the check of a user's
// home directory has ended, and returns the function that undoes it. A
// test that disconnects before that would cancel the check.
func SetHomeCheckedHook(f func(user string)) (restore func()) {
	testHookHomeChecked = f
	return func() { testHookHomeChecked = nil }
}

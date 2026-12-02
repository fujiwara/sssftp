package sssftp

// SetHomeCheckedHook makes the server call f when the check of a user's
// home directory has ended, and returns the function that undoes it. A
// test that disconnects before that would cancel the check.
func SetHomeCheckedHook(f func(user string)) (restore func()) {
	testHookHomeChecked = f
	return func() { testHookHomeChecked = nil }
}

// SetCopySizes makes a rename copy objects larger than single bytes in
// parts of part bytes, and returns the function that undoes it. Tests have
// no objects of the 5 GiB that is the limit of one copy.
func SetCopySizes(single, part int64) (restore func()) {
	oldSingle, oldPart := maxCopySize, copyPartSize
	maxCopySize, copyPartSize = single, part
	return func() { maxCopySize, copyPartSize = oldSingle, oldPart }
}

package config

// reset forgets what was loaded, the sections and the defaults, for the
// next test.
func reset() {
	st.Lock()
	defer st.Unlock()
	st.embedded, st.explicit, st.dump, st.project, st.hosted = nil, "", false, "", false
	st.defaults, st.sections, st.asked, st.buildTime = nil, nil, nil, nil
	st.loaded, st.files, st.envSet, st.warnings, st.loadErr, st.getErrs, st.booted, st.dumped = false, nil, nil, nil, nil, nil, false, false
}

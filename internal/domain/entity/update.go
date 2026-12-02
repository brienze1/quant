package entity

// UpdateInfo describes the result of an update check: the running version, the
// latest published version, and whether an upgrade is available.
type UpdateInfo struct {
	CurrentVersion  string `json:"currentVersion"`
	LatestVersion   string `json:"latestVersion"`
	UpdateAvailable bool   `json:"updateAvailable"`
	ReleaseNotes    string `json:"releaseNotes"`
	ReleaseURL      string `json:"releaseUrl"`
}

// UpdateProgress is one step of an in-progress upgrade, as reported to the UI.
type UpdateProgress struct {
	// Percent is a milestone estimate (0-100). Homebrew reports no real
	// progress, so it advances on the steps the formula is known to print and
	// never moves backwards.
	Percent int    `json:"percent"`
	Stage   string `json:"stage"`
	// Line is the latest line of upgrade output.
	Line string `json:"line"`
}

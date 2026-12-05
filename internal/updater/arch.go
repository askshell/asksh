package updater

func detectArch(goos, goarch string) string {
	if goos == "darwin" && goarch == "amd64" && isRosettaTranslated() {
		return "arm64"
	}
	return goarch
}

//go:build !darwin

package updater

func isRosettaTranslated() bool {
	return false
}

//go:build !linux

package cli

func exchangeSystemImage(candidate, dest string) error {
	return errUpgradeAdministrator
}

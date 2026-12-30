// Command cozystack-velero-plugin is the Velero plugin binary the velero
// package adds to the Velero server.
package main

import (
	"github.com/sirupsen/logrus"
	"github.com/vmware-tanzu/velero/pkg/plugin/framework"

	"github.com/cozystack/cozystack/internal/veleroplugin"
)

func main() {
	framework.NewServer().
		RegisterRestoreItemAction("cozystack.io/skip-foreign-helm-release", newForeignHelmReleaseAction).
		Serve()
}

func newForeignHelmReleaseAction(logger logrus.FieldLogger) (any, error) {
	return veleroplugin.NewForeignHelmReleaseAction(logger), nil
}

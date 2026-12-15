//go:build !darwin

package sysproxy

import "context"

func readSystemProxy(context.Context) systemProxy {
	return systemProxy{}
}

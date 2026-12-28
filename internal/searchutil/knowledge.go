package searchutil

import "github.com/Tencent/WeKnora/internal/types"

func IsDisabledGitKnowledge(k *types.Knowledge) bool {
	return k.Channel == types.ConnectorTypeGitRepo && k.EnableStatus == "disabled"
}

package contracts

import (
	"strings"

	"github.com/sjawhar/envoy/listenerwire/native"
)

const TaskSubagentPrefix = native.TaskSubagentPrefix

func TaskSubagentOwner(address string) (string, bool) { return native.TaskSubagentOwner(address) }

func TaskSubagentTopicOwner(topic string) (string, bool) {
	address, ok := strings.CutPrefix(topic, AgentTopicPrefix)
	if !ok {
		return "", false
	}
	if strings.ContainsRune(address, '.') {
		legacy, ok := LegacyTwin(topic)
		if !ok {
			return "", false
		}
		address = strings.TrimPrefix(legacy, AgentTopicPrefix)
	}
	return TaskSubagentOwner(address)
}

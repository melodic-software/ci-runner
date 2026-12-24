package seccomp

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
)

const UserNS = "userns"

// https://github.com/moby/profiles/blob/seccomp/v0.2.3/seccomp/default.json
const MobyDefaultBlobSHA = "ea5a494afb8d64898fa0f4f47ae0c4f5ba9cbbc9"

//go:embed moby-default.json
var mobyDefault []byte

const (
	cloneNewUser = 0x10000000
	// cloneNewPIDNS is CLONE_NEWPID|CLONE_NEWNS, which sandbox-runtime's apply-seccomp unshares without
	// CLONE_NEWUSER after making its user namespace: https://github.com/anthropics/sandbox-runtime/blob/HEAD/vendor/seccomp-src/apply-seccomp.c
	cloneNewPIDNS = 0x20020000
)

// The kernel still requires CAP_SYS_ADMIN in the owning user namespace for mount, umount2, pivot_root
// and unshare(CLONE_NEWPID|CLONE_NEWNS): https://man7.org/linux/man-pages/man7/user_namespaces.7.html
var userNSRules = []map[string]any{
	{
		"names":    []string{"clone"},
		"action":   "SCMP_ACT_ALLOW",
		"args":     []map[string]any{{"index": 0, "value": cloneNewUser, "valueTwo": cloneNewUser, "op": "SCMP_CMP_MASKED_EQ"}},
		"comment":  "ci-runner userns: clone with CLONE_NEWUSER",
		"excludes": map[string]any{"caps": []string{"CAP_SYS_ADMIN"}, "arches": []string{"s390", "s390x"}},
	},
	{
		"names":    []string{"unshare"},
		"action":   "SCMP_ACT_ALLOW",
		"args":     []map[string]any{{"index": 0, "value": cloneNewUser, "valueTwo": cloneNewUser, "op": "SCMP_CMP_MASKED_EQ"}},
		"comment":  "ci-runner userns: unshare with CLONE_NEWUSER",
		"excludes": map[string]any{"caps": []string{"CAP_SYS_ADMIN"}},
	},
	{
		"names":    []string{"unshare"},
		"action":   "SCMP_ACT_ALLOW",
		"args":     []map[string]any{{"index": 0, "value": cloneNewPIDNS, "valueTwo": cloneNewPIDNS, "op": "SCMP_CMP_MASKED_EQ"}},
		"comment":  "ci-runner userns: unshare with CLONE_NEWPID|CLONE_NEWNS inside a job-created user namespace",
		"excludes": map[string]any{"caps": []string{"CAP_SYS_ADMIN"}},
	},
	{
		"names":    []string{"mount", "umount2", "pivot_root"},
		"action":   "SCMP_ACT_ALLOW",
		"comment":  "ci-runner userns: mount, umount2 and pivot_root for bubblewrap",
		"excludes": map[string]any{"caps": []string{"CAP_SYS_ADMIN"}},
	},
}

func Names() []string { return []string{UserNS} }

func Valid(name string) bool { return slices.Contains(Names(), name) }

func Profile(name string) ([]byte, error) {
	if name != UserNS {
		return nil, fmt.Errorf("unknown seccomp profile %q", name)
	}
	return userNSProfile()
}

func userNSProfile() ([]byte, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal(mobyDefault, &document); err != nil {
		return nil, fmt.Errorf("decode embedded moby seccomp profile: %w", err)
	}
	var syscalls []json.RawMessage
	if err := json.Unmarshal(document["syscalls"], &syscalls); err != nil {
		return nil, fmt.Errorf("decode embedded moby seccomp syscalls: %w", err)
	}
	insertAt := -1
	for index, raw := range syscalls {
		var rule struct {
			Names []string `json:"names"`
			Args  []any    `json:"args"`
		}
		if err := json.Unmarshal(raw, &rule); err != nil {
			return nil, fmt.Errorf("decode embedded moby seccomp rule %d: %w", index, err)
		}
		if slices.Equal(rule.Names, []string{"clone"}) && len(rule.Args) > 0 {
			insertAt = index + 1
		}
	}
	if insertAt < 0 {
		return nil, fmt.Errorf("embedded moby seccomp profile has no conditional clone rule")
	}
	added := make([]json.RawMessage, 0, len(userNSRules))
	for _, rule := range userNSRules {
		raw, err := json.Marshal(rule)
		if err != nil {
			return nil, err
		}
		added = append(added, raw)
	}
	syscalls = slices.Insert(syscalls, insertAt, added...)
	encoded, err := json.Marshal(syscalls)
	if err != nil {
		return nil, err
	}
	document["syscalls"] = encoded
	return json.Marshal(document)
}

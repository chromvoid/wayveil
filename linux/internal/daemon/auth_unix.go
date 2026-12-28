//go:build !windows

package daemon

import (
	"context"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"time"
)

func (a Authorizer) Authorize(ctx context.Context, peer Peer) (bool, string) {
	if peer.UID == 0 {
		return true, "root"
	}
	member := a.GroupMember
	if member == nil {
		member = wayveilGroupMember
	}
	if member(peer) {
		return true, "group"
	}
	local := a.LocalSession
	if local == nil {
		local = func(ctx context.Context, uid uint32) bool {
			return activeLocalSession(ctx, uid, func(ctx context.Context, args ...string) ([]byte, error) {
				return exec.CommandContext(ctx, "/usr/bin/loginctl", args...).Output()
			})
		}
	}
	if local(ctx, peer.UID) {
		return true, "session"
	}
	return false, "forbidden"
}

func wayveilGroupMember(peer Peer) bool {
	group, err := user.LookupGroup("wayveil")
	if err != nil {
		return false
	}
	if group.Gid == strconv.FormatUint(uint64(peer.GID), 10) {
		return true
	}
	account, err := user.LookupId(strconv.FormatUint(uint64(peer.UID), 10))
	if err != nil {
		return false
	}
	groups, err := account.GroupIds()
	if err != nil {
		return false
	}
	for _, gid := range groups {
		if gid == group.Gid {
			return true
		}
	}
	return false
}

type loginCommand func(context.Context, ...string) ([]byte, error)

func activeLocalSession(ctx context.Context, uid uint32, run loginCommand) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	data, err := run(ctx, "show-user", "--no-pager", "--property=Sessions", "--value", "--", strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return false
	}
	for _, session := range strings.Fields(string(data)) {
		data, err := run(ctx, "show-session", "--no-pager", "--property=Active", "--property=Remote", "--property=Seat", "--property=User", "--", session)
		if err != nil {
			continue
		}
		properties := make(map[string]string)
		for _, line := range strings.Split(string(data), "\n") {
			key, value, found := strings.Cut(line, "=")
			if found {
				properties[key] = value
			}
		}
		if properties["Active"] == "yes" && properties["Remote"] == "no" && properties["Seat"] != "" && properties["User"] == strconv.FormatUint(uint64(uid), 10) {
			return true
		}
	}
	return false
}

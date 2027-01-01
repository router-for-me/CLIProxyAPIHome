package subscribe

import (
	"context"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/dispatch"
)

// ClientHeartbeatV1 is both the subscription opt-in and the heartbeat PING payload.
const ClientHeartbeatV1 = "home-heartbeat/1"

// MembershipLeaveV1 requests an opaque receipt for this subscription only.
const MembershipLeaveV1 = "home-leave/1"

// handleConfig preserves the membership arguments and ACK for older clients.
func handleConfig(ctx context.Context, env dispatch.Env, args []string) dispatch.Reply {
	leave := len(args) >= 3 && args[len(args)-1] == MembershipLeaveV1
	if leave {
		args = args[:len(args)-1]
	}
	clientHeartbeat := len(args) >= 3 && args[len(args)-1] == ClientHeartbeatV1
	if clientHeartbeat {
		args = args[:len(args)-1]
	}
	if len(args) < 2 || len(args) > 5 {
		return dispatch.Err("wrong number of arguments for 'subscribe' command")
	}

	if env.Conn == nil || env.Conn.SubscribeConfigYAML == nil {
		return dispatch.Err("subscribe not supported")
	}

	protocolVersion := 0
	lifecycleConfigRevision := int64(0)
	takeover := false
	instanceID := ""
	if len(args) >= 3 {
		parsedRevision, errParse := strconv.ParseInt(strings.TrimSpace(args[2]), 10, 64)
		if errParse != nil || parsedRevision < 1 {
			return dispatch.Err("invalid lifecycle configuration revision")
		}
		protocolVersion = 1
		lifecycleConfigRevision = parsedRevision
	}
	if len(args) == 4 {
		instanceID = strings.TrimSpace(args[3])
	}
	if len(args) == 5 {
		if !strings.EqualFold(strings.TrimSpace(args[3]), "takeover") {
			return dispatch.Err("invalid membership takeover mode")
		}
		takeover = true
		instanceID = strings.TrimSpace(args[4])
	}
	if instanceID != "" {
		if len(instanceID) > 64 {
			return dispatch.Err("invalid membership instance ID")
		}
		parsedInstanceID, errParse := uuid.Parse(instanceID)
		if errParse != nil || parsedInstanceID.String() != strings.ToLower(instanceID) {
			return dispatch.Err("invalid membership instance ID")
		}
	} else if len(args) >= 4 {
		return dispatch.Err("invalid membership instance ID")
	}
	if leave && (!clientHeartbeat || instanceID == "" || env.Conn.SubscribeMembership == nil) {
		return dispatch.Err("membership leave requires a versioned subscription")
	}

	var lifetimeMetadata *cluster.ConnectionLifetime
	subscribed := env.Conn.IsSubscribed != nil && env.Conn.IsSubscribed()
	if subscribed {
		if lifetime, attached := env.Conn.SubscriptionLifetime(); attached {
			lifetimeMetadata = &lifetime
		}
	} else if env.Conn.SubscribeMembership != nil {
		lifetime, errMembership := env.Conn.SubscribeMembership(ctx, protocolVersion, lifecycleConfigRevision, takeover, instanceID)
		if errMembership != nil {
			return dispatch.Err(errMembership.Error())
		}
		lifetimeMetadata = &lifetime
	}

	count, errSub := env.Conn.SubscribeConfigYAML()
	if errSub != nil {
		return dispatch.Err(errSub.Error())
	}
	if !subscribed {
		env.Conn.ClientHeartbeat = clientHeartbeat
		env.Conn.MembershipLeave = leave
	}

	return dispatch.Reply{
		Kind:                 dispatch.ReplyKindArray,
		SubscriptionLifetime: lifetimeMetadata,
		Array: []dispatch.Reply{
			dispatch.BulkString([]byte("subscribe")),
			dispatch.BulkString([]byte("config")),
			dispatch.Integer(count),
		},
	}
}

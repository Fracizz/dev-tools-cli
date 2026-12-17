// Package policy 是执行前的闸门：默认拒绝写操作，破坏性语句需要显式放行。
// 所有模块的入口都必须经过 Check，模块自身不做安全判断。
package policy

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// 内置黑名单：无论 profile 怎么配，命中这些都需要 --yes + allow_danger。
var builtinDanger = map[profile.Kind][]*regexp.Regexp{
	profile.KindMySQL: {
		regexp.MustCompile(`(?i)^\s*drop\s+(database|table|index)\b`),
		regexp.MustCompile(`(?i)^\s*truncate\b`),
		regexp.MustCompile(`(?i)\bgrant\b|\brevoke\b`),
	},
	profile.KindRedis: {
		regexp.MustCompile(`(?i)^(flushall|flushdb|shutdown|config|debug|replicaof|slaveof|cluster|swapdb|migrate|script\s+flush|failover|reset)\b`),
	},
	profile.KindSSH: {
		regexp.MustCompile(`\brm\s+-[a-zA-Z]*[rf]`),
		regexp.MustCompile(`\b(mkfs|dd\s+if=|shutdown|reboot|halt|init\s+0)\b`),
		regexp.MustCompile(`>\s*/dev/sd[a-z]`),
		regexp.MustCompile(`:\(\)\s*\{.*\};:`), // fork bomb
	},
}

// 只读判定：这些开头的 SQL / Redis 命令视为读。
var readOnlySQL = regexp.MustCompile(`(?i)^\s*(select|show|describe|desc|explain|with)\b`)

// 无 WHERE 的全表 delete / update 单独判断：RE2 没有负向先行断言，拆成两步。
var (
	sqlDeleteOrUpdate = regexp.MustCompile(`(?i)^\s*(delete|update)\b`)
	sqlHasWhere       = regexp.MustCompile(`(?i)\bwhere\b`)
)

// 写命令判定：动作本身没标 Write，但 payload 其实在改数据时（典型是 redis.cmd 透传），
// 仍然要落到写闸门上，否则只读目标形同虚设。
var writeByPayload = map[profile.Kind]*regexp.Regexp{
	profile.KindMySQL: regexp.MustCompile(`(?i)^\s*(insert|update|delete|replace|truncate|drop|alter|create|grant|revoke|rename|load\s+data)\b`),
	profile.KindRedis: regexp.MustCompile(`(?i)^(set|setex|setnx|psetex|getset|append|incr|incrby|decr|decrby|del|unlink|expire|pexpire|persist|rename|renamenx|move|copy|restore|hset|hdel|hincrby|lpush|rpush|lpop|rpop|lset|lrem|ltrim|sadd|srem|spop|smove|zadd|zrem|zincrby|xadd|xdel|xtrim|setbit|setrange|bitop|pfadd|pfmerge|getdel|flushall|flushdb)\b`),
}

// Decision 是一次检查的结果，用于记录层留痕。
type Decision struct {
	Allowed bool
	Reason  string
}

// Check 校验一次调用是否放行。
//   - action.Write 为真时，目标必须 allow_write，且用户传了 --write
//   - action.Danger 或命中内置黑名单时，额外要求 allow_danger + --yes
//   - target.Allow 非空时作为白名单，target.Deny 始终生效
func Check(a *registry.Action, t *profile.Target, req *registry.Request, payload string) error {
	kind := profile.Kind("")
	if t != nil {
		kind = t.Kind
	}
	// 动作没标 Write，但 payload 本身在改数据（redis.cmd 透传、db.query 夹带写语句）时同样要过写闸门。
	if passthrough := isWritePassthrough(a, payload); a.Write || passthrough || isWritePayload(kind, payload) {
		if !req.Write {
			if passthrough {
				return fmt.Errorf("%s 的内容不在只读白名单内，按写操作处理：需要显式加 --write", a.ID())
			}
			return fmt.Errorf("%s 会修改数据：需要显式加 --write", a.ID())
		}
		if t != nil && !t.AllowWrite {
			return fmt.Errorf("目标 %q 是只读的：要放行请在 config.yaml 里给它设 allow_write: true", t.Name)
		}
	}

	if t == nil {
		return nil
	}

	for _, pat := range t.Deny {
		re, err := regexp.Compile(pat)
		if err != nil {
			return fmt.Errorf("目标 %q 的 deny 规则 %q 无法编译：%w", t.Name, pat, err)
		}
		if re.MatchString(payload) {
			return fmt.Errorf("被目标 %q 的 deny 规则 %q 拦截", t.Name, pat)
		}
	}

	if len(t.Allow) > 0 && payload != "" {
		matched := false
		for _, pat := range t.Allow {
			re, err := regexp.Compile(pat)
			if err != nil {
				return fmt.Errorf("目标 %q 的 allow 规则 %q 无法编译：%w", t.Name, pat, err)
			}
			if re.MatchString(payload) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("目标 %q 配了 allow 白名单，当前内容不在其中", t.Name)
		}
	}

	danger := a.Danger || matchDanger(t.Kind, payload) || isFullTableWrite(t.Kind, payload)
	if danger {
		if !t.AllowDanger {
			return fmt.Errorf("这是破坏性操作，目标 %q 未开启 allow_danger", t.Name)
		}
		if !req.Yes {
			return fmt.Errorf("这是破坏性操作：确认无误请加 --yes")
		}
	}
	return nil
}

// isWritePassthrough 判断透传动词（ssh.exec / redis.cmd）的内容是否需要按写操作处理。
func isWritePassthrough(a *registry.Action, payload string) bool {
	switch a.ID() {
	case "ssh.exec":
		return !isReadOnlyShell(payload)
	case "redis.cmd":
		return !isReadOnlyRedis(payload)
	}
	return false
}

// isWritePayload 判断 payload 是否实际在写数据。
func isWritePayload(k profile.Kind, payload string) bool {
	if payload == "" {
		return false
	}
	re, ok := writeByPayload[k]
	if !ok {
		return false
	}
	return re.MatchString(strings.TrimSpace(payload))
}

// isFullTableWrite 判断是不是没带 WHERE 的全表 delete / update。
func isFullTableWrite(k profile.Kind, payload string) bool {
	if k != profile.KindMySQL || payload == "" {
		return false
	}
	return sqlDeleteOrUpdate.MatchString(payload) && !sqlHasWhere.MatchString(payload)
}

func matchDanger(k profile.Kind, payload string) bool {
	if payload == "" {
		return false
	}
	for _, re := range builtinDanger[k] {
		if re.MatchString(payload) {
			return true
		}
	}
	return false
}

// IsReadOnlySQL 判断一条 SQL 是否只读；多语句一律视为非只读。
func IsReadOnlySQL(sql string) bool {
	if strings.Count(strings.TrimRight(strings.TrimSpace(sql), ";"), ";") > 0 {
		return false
	}
	return readOnlySQL.MatchString(sql)
}

// GuardSQL 在只读目标上拦截写语句，给出比通用报错更准的提示。
func GuardSQL(t *profile.Target, sql string) error {
	if t == nil || t.AllowWrite {
		return nil
	}
	if !IsReadOnlySQL(sql) {
		return fmt.Errorf("目标 %q 只读，拒绝执行非 SELECT/SHOW/EXPLAIN 语句", t.Name)
	}
	return nil
}

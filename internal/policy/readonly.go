package policy

import (
	"errors"
	"slices"
	"strings"
)

// 本文件处理两个「透传」动词（ssh.exec / redis.cmd）的只读判定。
// 原则是白名单：认得出是只读的才放行，其余一律按写操作过闸门。
// 它是防误操作的闸门，不是沙箱；目标账号本身的权限仍应收紧。

// words 把空格分隔的清单转成集合。
func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// ---- Redis ----

var redisReadCmds = words(`get mget strlen getrange exists type ttl pttl expiretime pexpiretime
	keys scan hscan sscan zscan hget hmget hgetall hkeys hvals hlen hexists hstrlen hrandfield
	llen lrange lindex lpos smembers scard sismember smismember srandmember sinter sunion sdiff sintercard
	zrange zrevrange zrangebyscore zrevrangebyscore zrangebylex zrevrangebylex zcard zcount zscore zmscore
	zrank zrevrank zlexcount zrandmember zinter zunion zdiff zintercard
	xrange xrevrange xlen xread xpending xinfo getbit bitcount bitpos bitfield_ro pfcount
	geopos geodist geohash geosearch georadius_ro georadiusbymember_ro sort_ro eval_ro evalsha_ro fcall_ro
	dbsize info ping echo time dump randomkey lolwut command role lastsave`)

// 带子命令的 Redis 命令：只放行列出的子命令。
var redisReadSubCmds = map[string]map[string]bool{
	"memory":  words("usage stats doctor"),
	"object":  words("encoding freq idletime refcount"),
	"client":  words("list getname info id"),
	"slowlog": words("get len"),
	"latency": words("latest history"),
	"pubsub":  words("channels numsub numpat"),
	"cluster": words("info nodes slots shards keyslot"),
	"config":  words("get"),
	"acl":     words("whoami"),
}

func isReadOnlyRedis(payload string) bool {
	f := strings.Fields(strings.ToLower(payload))
	if len(f) == 0 {
		return true
	}
	if subs, ok := redisReadSubCmds[f[0]]; ok {
		return len(f) > 1 && subs[f[1]]
	}
	return redisReadCmds[f[0]]
}

// ---- Shell ----

// 任意参数都不会改动远端状态的命令。
var shellSafeCmds = words(`cd ls cat zcat head tail grep egrep fgrep wc cut tr df du free ps uptime
	whoami id uname pwd stat echo test which md5sum sha1sum sha256sum readlink realpath basename dirname
	pgrep nproc lsblk lscpu vmstat iostat netstat true
	dir type findstr tasklist Get-ChildItem Get-Content Get-Process Get-Service`)

// 只有部分参数安全的命令，逐个检查参数。
var shellCheckedCmds = map[string]func(args []string) bool{
	"hostname": onlyArgs("-f -i -I -s -d"),
	"uniq":     onlyArgs("-c -d -u -i"),
	"nginx": func(a []string) bool {
		return len(a) == 1 && onlyArgs("-t -T -v -V")(a)
	},
	"date": func(a []string) bool {
		for _, s := range a {
			if !strings.HasPrefix(s, "+") && !slices.Contains([]string{"-u", "--utc", "-R", "-I", "-Iseconds"}, s) {
				return false
			}
		}
		return true
	},
	"find": func(a []string) bool {
		bad := words("-exec -execdir -ok -okdir -delete -fprint -fprint0 -fprintf -fls")
		return !slices.ContainsFunc(a, func(s string) bool { return bad[s] })
	},
	"sort": func(a []string) bool {
		for _, s := range a {
			if strings.HasPrefix(s, "--") {
				if hasAnyPrefix(s, "--o", "--comp", "--temp") {
					return false
				}
			} else if strings.HasPrefix(s, "-") && clusterHas(s, "oT", "kt") {
				return false
			}
		}
		return true
	},
	// getopt 允许缩写长选项，所以按最短无歧义前缀拦截。
	"journalctl": func(a []string) bool {
		return !slices.ContainsFunc(a, func(s string) bool {
			return hasAnyPrefix(s, "--vac", "--rot", "--fl", "--syn", "--se", "--up", "--rel", "--sm", "--cursor-")
		})
	},
	"ss": func(a []string) bool {
		for _, s := range a {
			if hasAnyPrefix(s, "--k", "--di") || (!strings.HasPrefix(s, "--") && strings.HasPrefix(s, "-") && clusterHas(s, "KD", "fAF")) {
				return false
			}
		}
		return true
	},
	"systemctl": func(a []string) bool {
		verbs := words("status is-active is-enabled is-failed list-units list-unit-files list-timers show cat")
		for _, s := range a {
			switch s {
			case "--no-pager", "--no-legend", "--user", "--all":
				continue
			}
			return verbs[s]
		}
		return false
	},
	"docker": func(a []string) bool {
		return len(a) > 0 && words("ps images logs inspect stats version info top port")[a[0]]
	},
	"ip": func(a []string) bool {
		i := 0
		for i < len(a) && words("-4 -6 -br -s -d -o -j -c")[a[i]] {
			i++
		}
		if i == len(a) || !words("a addr address l link r route n neigh rule")[a[i]] {
			return false
		}
		return i+1 == len(a) || words("show list get")[a[i+1]]
	},
}

func onlyArgs(allowed string) func([]string) bool {
	set := words(allowed)
	return func(a []string) bool {
		return !slices.ContainsFunc(a, func(s string) bool { return !set[s] })
	}
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}

// clusterHas 检查合并写法的短选项（如 -uo）里有没有 bad 中的字母；
// 遇到带值的选项字母（takesValue）后，剩余部分是它的值，不再检查。
func clusterHas(s, bad, takesValue string) bool {
	for _, c := range s[1:] {
		if strings.ContainsRune(bad, c) {
			return true
		}
		if strings.ContainsRune(takesValue, c) {
			return false
		}
	}
	return false
}

type shellWord struct {
	text string
	// expandable 表示未加引号的通配符可能把它展开成选项名。
	expandable bool
}

var errShell = errors.New("无法判定为只读的 shell 语法")

// splitShell 把命令行按 | || && ; 切成若干条命令。遇到重定向、命令替换、
// 变量展开等无法静态判定的语法时返回错误。引号内的限制同时照顾了
// Windows 目标（cmd 不把单引号当引号、也不认 \" 转义）。
func splitShell(s string) ([][]shellWord, error) {
	// 换行会分隔命令；PowerShell 还把弯引号当引号。
	if strings.ContainsAny(s, "\n\r‘’‚‛“”„") {
		return nil, errShell
	}
	var (
		cmds   [][]shellWord
		cur    []shellWord
		w      strings.Builder
		inWord bool
		glob   bool
	)
	endWord := func() {
		if !inWord {
			return
		}
		t := w.String()
		cur = append(cur, shellWord{t, glob && (strings.HasPrefix(t, "-") || strings.ContainsRune("*?[", rune((t + " ")[0])))})
		w.Reset()
		inWord, glob = false, false
	}
	endCmd := func() bool {
		endWord()
		if len(cur) == 0 {
			return false
		}
		cmds = append(cmds, cur)
		cur = nil
		return true
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ', '\t':
			endWord()
		case ';':
			if !endCmd() {
				return nil, errShell
			}
		case '|', '&':
			double := i+1 < len(s) && s[i+1] == c
			if (c == '&' && !double) || !endCmd() {
				return nil, errShell
			}
			if double {
				i++
			}
		case '\'':
			n := strings.IndexByte(s[i+1:], '\'')
			if n < 0 || strings.ContainsAny(s[i+1:i+1+n], `&|<>"`) {
				return nil, errShell
			}
			w.WriteString(s[i+1 : i+1+n])
			inWord = true
			i += n + 1
		case '"':
			inWord = true
			closed := false
			for i++; i < len(s) && !closed; i++ {
				switch s[i] {
				case '"':
					closed = true
					i--
				case '$', '`':
					return nil, errShell
				case '\\':
					if i+1 >= len(s) || s[i+1] == '"' {
						return nil, errShell
					}
					if s[i+1] != '\\' {
						w.WriteByte('\\')
					}
					i++
					w.WriteByte(s[i])
				default:
					w.WriteByte(s[i])
				}
			}
			if !closed {
				return nil, errShell
			}
		case '$', '`', '\\', '<', '>', '(', ')', '{', '}', '^':
			return nil, errShell
		case '#':
			if !inWord {
				return nil, errShell
			}
			w.WriteByte(c)
		default:
			glob = glob || c == '*' || c == '?' || c == '['
			w.WriteByte(c)
			inWord = true
		}
	}
	endCmd()
	return cmds, nil
}

func isReadOnlyShell(line string) bool {
	cmds, err := splitShell(line)
	if err != nil {
		return false
	}
	for _, c := range cmds {
		name := c[0].text
		if shellSafeCmds[name] {
			continue
		}
		check, ok := shellCheckedCmds[name]
		if !ok {
			return false
		}
		args := make([]string, 0, len(c)-1)
		for _, a := range c[1:] {
			if a.expandable {
				return false
			}
			args = append(args, a.text)
		}
		if !check(args) {
			return false
		}
	}
	return true
}

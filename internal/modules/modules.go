// Package modules 汇总所有内置模块的注册入口。
// 新增模块只需在这里加一行 Register，CLI 与 MCP 两个出口自动获得对应能力。
package modules

import (
	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/modules/gitlab"
	"github.com/Fracizz/dev-tools-cli/internal/modules/jenkins"
	"github.com/Fracizz/dev-tools-cli/internal/modules/mysql"
	"github.com/Fracizz/dev-tools-cli/internal/modules/redis"
	"github.com/Fracizz/dev-tools-cli/internal/modules/ssh"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// RegisterAll 注册全部内置模块。各模块在自己的包里实现 Register(a, r)：
// 把动词放进 registry，并为自己的目标类型登记连接解析器。
func RegisterAll(a *app.App, r *registry.Registry) {
	gitlab.Register(a, r)
	jenkins.Register(a, r)
	mysql.Register(a, r)
	redis.Register(a, r)
	ssh.Register(a, r)
}

package authz

var TokenUsageRead = Permission{Resource: "token_usage", Action: ActionRead}

func init() {
	RegisterResource(ResourceDefinition{Resource: "token_usage", LabelKey: "令牌积分统计", Actions: []ActionDefinition{{Action: ActionRead, LabelKey: "查看统计", DescriptionKey: "查询本人管理令牌的余额、趋势和消费明细", DefaultRoles: []string{BuiltInRoleAdmin}}}})
}

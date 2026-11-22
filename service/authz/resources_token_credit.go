package authz

var TokenCreditRead = Permission{Resource: "token_credit", Action: ActionRead}
var TokenCreditWrite = Permission{Resource: "token_credit", Action: ActionWrite}

func init() {
	RegisterResource(ResourceDefinition{Resource: "token_credit", LabelKey: "积分充值", Actions: []ActionDefinition{
		{Action: ActionRead, LabelKey: "查询充值", DescriptionKey: "查询本人管理令牌的积分充值回执", DefaultRoles: []string{BuiltInRoleAdmin}},
		{Action: ActionWrite, LabelKey: "增加积分", DescriptionKey: "按固定业务编号为本人管理的令牌增加积分", DefaultRoles: []string{BuiltInRoleAdmin}},
	}})
}

package authz

var TokenUsageRead = Permission{Resource: "token_usage", Action: ActionRead}

func init() {
	RegisterResource(ResourceDefinition{Resource: "token_usage", LabelKey: "Token usage", Actions: []ActionDefinition{{Action: ActionRead, LabelKey: "View usage", DescriptionKey: "View balances, trends and usage details for your managed API keys", DefaultRoles: []string{BuiltInRoleAdmin}}}})
}

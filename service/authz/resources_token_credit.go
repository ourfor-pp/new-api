package authz

var TokenCreditRead = Permission{Resource: "token_credit", Action: ActionRead}
var TokenCreditWrite = Permission{Resource: "token_credit", Action: ActionWrite}

func init() {
	RegisterResource(ResourceDefinition{Resource: "token_credit", LabelKey: "Token credits", Actions: []ActionDefinition{
		{Action: ActionRead, LabelKey: "View credits", DescriptionKey: "View credit receipts for your managed API keys", DefaultRoles: []string{BuiltInRoleAdmin}},
		{Action: ActionWrite, LabelKey: "Add credits", DescriptionKey: "Add credits to your managed API keys using a unique operation ID", DefaultRoles: []string{BuiltInRoleAdmin}},
	}})
}

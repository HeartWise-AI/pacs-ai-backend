package types

type AddContactForm struct {
	Token    string
	ClientIP string
	Name     string
	Email    string
	Message  string
}

type Subscribe struct {
	Token    string
	ClientIP string
	Email    string
}

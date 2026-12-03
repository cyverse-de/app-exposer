package vicepages

// loginPageData is the template data for the Swagger UI login page.
type loginPageData struct {
	AuthLink string
}

// LoginPageHTML renders the branded Swagger UI login page. authLink is the
// OIDC authorization URL the login button points at; html/template escapes it
// in the href context.
func LoginPageHTML(authLink string) (string, error) {
	return render(loginTemplate, loginPageData{AuthLink: authLink})
}

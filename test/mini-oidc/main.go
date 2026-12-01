package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/canonical/lxd/test/mini-oidc/storage"
)

func init() {
	storage.RegisterClients(
		storage.LXDDeviceClient("device"),
	)
}

func main() {
	port := os.Args[1]
	issuer := fmt.Sprintf("http://127.0.0.1:%s/", port)

	// Setup the OIDC provider.
	key := sha256.Sum256([]byte("test"))
	router := chi.NewRouter()
	users := &userStore{}
	storage := storage.NewStorage(users)

	// Create the provider.
	config := &op.Config{
		CryptoKey:               key,
		CodeMethodS256:          true,
		AuthMethodPost:          true,
		AuthMethodPrivateKeyJWT: true,
		GrantTypeRefreshToken:   true,
		RequestObjectSupported:  true,
		DeviceAuthorization: op.DeviceAuthorizationConfig{
			Lifetime: 5 * time.Minute,
			// Poll as frequently as possible (the interval is sent in whole seconds) to speed up tests.
			PollInterval: time.Second,
			UserFormPath: "/device",
			UserCode:     op.UserCodeBase20,
		},
	}

	provider, err := op.NewOpenIDProvider(issuer, config, storage, op.WithAllowInsecure()) //nolint:staticcheck,unused // SA1019 to be replaced by Mark L.
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// Only configure device code authentication.
	router.HandleFunc("/device", func(w http.ResponseWriter, r *http.Request) {
		userCodeHandler(storage, r)
	})

	// Register the root to handle discovery.
	router.Mount("/", http.Handler(provider))

	// Start listening.
	server := &http.Server{
		Addr:    "127.0.0.1:" + port,
		Handler: router,
	}

	err = server.ListenAndServe()
	if err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func userCodeHandler(storage *storage.Storage, r *http.Request) {
	user := readUser()

	err := r.ParseForm()
	if err != nil {
		return
	}

	userCode := r.Form.Get("user_code")
	if userCode == "" {
		return
	}

	if user.Name == "" {
		_ = storage.DenyDeviceAuthorization(r.Context(), userCode)
		return
	}

	err = storage.CompleteDeviceAuthorization(r.Context(), userCode, user.Name, user.Audience)
	if err != nil {
		return
	}

	fmt.Printf("%s => %s\n", userCode, user.Name)
}

// user is the format of the user file passed as the second argument.
// The file is read on every request so that tests can change the user without restarting mini-oidc.
type user struct {
	// Name is the subject of the user. If empty, device authorization is denied.
	Name string `json:"name"`

	// Email is the email address of the user.
	Email string `json:"email"`

	// EmailVerified is returned as the "email_verified" claim. It is any type so that non-boolean values can be
	// returned. If it is not set, the claim is omitted.
	EmailVerified any `json:"email_verified"`

	// Audience is added to the audience of issued access tokens (in addition to the client ID).
	Audience []string `json:"audience"`

	// ExtraClaims are returned as additional claims. They take precedence over the claims above.
	ExtraClaims map[string]any `json:"extra_claims"`
}

func readUser() user {
	var u user

	content, err := os.ReadFile(os.Args[2])
	if err != nil {
		return u
	}

	err = json.Unmarshal(content, &u)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed parsing user file: %v\n", err)
		return user{}
	}

	return u
}

// toStorageUser converts the user into a [storage.User].
func (u user) toStorageUser() *storage.User {
	storageUser := &storage.User{
		ID:       u.Name,
		Username: u.Name,
		Email:    u.Email,
	}

	storageUser.ExtraClaims = map[string]any{}
	if u.EmailVerified != nil {
		storageUser.ExtraClaims["email_verified"] = u.EmailVerified
	}

	for k, v := range u.ExtraClaims {
		storageUser.ExtraClaims[k] = v
	}

	return storageUser
}

type userStore struct{}

// ExampleClientID returns an example client ID.
func (u userStore) ExampleClientID() string {
	return "service"
}

// GetUserByID returns a user by ID.
func (u userStore) GetUserByID(string) *storage.User {
	return readUser().toStorageUser()
}

// GetUserByUsername returns a user by username.
func (u userStore) GetUserByUsername(string) *storage.User {
	return readUser().toStorageUser()
}

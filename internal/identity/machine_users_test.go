package identity

import "testing"

func TestMachineUserCannotUseInteractiveOAuthOrSessionPaths(t *testing.T) {
	user := User{ID: "machine", Status: StatusActive, MachineOrganizationID: "org"}
	if err := requireInteractiveUser(user); err == nil {
		t.Fatal("machine user was accepted by an interactive OAuth path")
	}
	if !user.IsMachineUser() {
		t.Fatal("machine user marker was not exposed by the identity projection")
	}
}

package cli

import "testing"

func TestSetupCreateInputAssignsServedDeployment(t *testing.T) {
	for _, test := range []struct {
		name, local, management, cell, want string
		wantErr                             bool
	}{
		{name: "management deployment", management: "Deployment-Local", want: "deployment-local"},
		{name: "local deployment wins", local: "deploy-a", management: "deploy-b", want: "deploy-a"},
		{name: "legacy cell", cell: "cell-a", want: "cell-a"},
		{name: "unset keeps legacy default", want: ""},
		{name: "conflicting authorities", local: "deploy-a", cell: "cell-a", wantErr: true},
		{name: "invalid deployment", management: "bad id!", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KORA_ENGINE_LOCAL_DEPLOYMENT_ID", test.local)
			t.Setenv("KORA_ENGINE_DEPLOYMENT_ID", test.management)
			t.Setenv("KORA_ENGINE_CELL_ID", test.cell)
			input, err := setupCreateInput()
			if test.wantErr {
				if err == nil {
					t.Fatalf("setup input accepted %+v", test)
				}
				return
			}
			if err != nil {
				t.Fatal("setup input:", err)
			}
			if input.RuntimeCellID != test.want {
				t.Fatalf("RuntimeCellID = %q, want %q", input.RuntimeCellID, test.want)
			}
		})
	}
}

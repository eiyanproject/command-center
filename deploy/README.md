# deploy/

Files installed into the Alpine container.

| File | Purpose |
|---|---|
| `install.sh` | Installer run inside the container |
| `cc.openrc` | OpenRC service definition |
| `env.example` | Every `CC_*` setting, with comments |
| `actions.yaml` | The predefined commands offered in the UI |
| `monitoring/` | Alert rules and the snippet that registers the app with homelab-monitoring |

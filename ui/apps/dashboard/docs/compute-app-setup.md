# Prepare an app for Inngest Compute

Open a terminal in your app directory and start Docker. The Inngest CLI builds a container image from this directory. Put your Dockerfile and `inngest.toml` here.

## Dockerfile

Use a Dockerfile that installs your dependencies, builds your app if needed, and starts the process that serves your Inngest functions or runs your Connect worker. For a Serve app, listen on a container-accessible address such as `0.0.0.0`. Run the image locally to check that the process starts.

## inngest.toml

For a Serve app listening on port 8080 at `/api/inngest`, a minimal configuration is:

```toml
[apps.my-app]
dockerfile = "./Dockerfile"
serve = { port = 8080, path = "/api/inngest" }
```

Replace `my-app` with your app name and match the port and path to your server. For a Connect worker, use a `connect` configuration. To print a commented example of both configurations, run:

```sh
npx inngest-cli@latest deploy example-config
```

Run `npx inngest-cli@latest login --force` to log in to the account that has Compute access, select only Production, and run `npx inngest-cli@latest deploy` in the same directory. If the CLI prompts for verification, follow its instructions. After your app syncs, open it in Production Apps and invoke a function to check your deployment.

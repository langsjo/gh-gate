{
  lib,
  buildGoModule,
  git,
  makeWrapper,
}:

let
  version = "0.1.0";
  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
    ];
  };
  vendorHash = "sha256-cWw2YH/i0SK5GJc8ifw59Z1HcGlKTY2ubrim8glgeSE=";
in
buildGoModule (finalAttrs: {
  pname = "gh-gate";
  inherit version src vendorHash;

  subPackages = [
    "cmd/gh-gate"
    "cmd/gh-gate-server"
  ];
  env.CGO_ENABLED = 0;
  ldflags = [
    "-s"
    "-w"
    # The server runs git as a subprocess and through net/http/cgi.
    "-X github.com/langsjo/gh-gate/internal/server.DefaultGit=${git}/bin/git"
  ];

  nativeBuildInputs = [ makeWrapper ];
  nativeCheckInputs = [ git ];
  # Run every package's tests, not only those of subPackages.
  checkPhase = ''
    runHook preCheck
    go test ./...
    runHook postCheck
  '';

  # The CLI shells out to git in the agent's repository; prefer the user's git.
  postInstall = ''
    wrapProgram $out/bin/gh-gate --suffix PATH : ${lib.makeBinPath [ git ]}
  '';

  passthru.fakeGithub = buildGoModule {
    pname = "gh-gate-fake-github";
    inherit version src vendorHash;
    subPackages = [ "internal/fakegithub/cmd/fake-github" ];
    env.CGO_ENABLED = 0;
    doCheck = false;
    nativeBuildInputs = [ makeWrapper ];
    postInstall = ''
      wrapProgram $out/bin/fake-github --prefix PATH : ${lib.makeBinPath [ git ]}
    '';
  };

  meta = {
    description = "GitHub actions on the owner's account, approved per request";
    homepage = "https://github.com/langsjo/gh-gate";
    license = lib.licenses.mit;
    mainProgram = "gh-gate";
  };
})

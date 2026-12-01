{
  description = "gitea-mq – merge queue for Gitea";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
  };

  outputs =
    {
      self,
      nixpkgs,
    }:
    let
      inherit (nixpkgs) lib;
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];
      eachSystem = lib.genAttrs systems;
      pkgsFor = system: nixpkgs.legacyPackages.${system};

      treefmtFor =
        system:
        let
          pkgs = pkgsFor system;
        in
        pkgs.treefmt.withConfig {
          runtimeInputs = [
            pkgs.gofumpt
            pkgs.nixfmt
          ];
          settings.formatter = {
            gofumpt = {
              command = "gofumpt";
              options = [ "-w" ];
              includes = [ "*.go" ];
            };
            nixfmt = {
              command = "nixfmt";
              includes = [ "*.nix" ];
            };
          };
        };
    in
    {
      nixosModules.default = ./nix/module.nix;

      packages = eachSystem (
        system:
        let
          pkgs = pkgsFor system;
          gitea-mq = pkgs.callPackage ./nix/package.nix { };
        in
        {
          inherit gitea-mq;
          default = gitea-mq;
        }
        // lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          gitea-mq-docker = pkgs.callPackage ./nix/docker.nix { inherit gitea-mq; };
        }
      );

      devShells = eachSystem (
        system:
        let
          pkgs = pkgsFor system;
        in
        {
          default = pkgs.callPackage ./nix/devshell.nix {
            inherit (self.packages.${system}) gitea-mq;
          };
        }
      );

      formatter = eachSystem treefmtFor;

      checks = eachSystem (
        system:
        let
          pkgs = pkgsFor system;
          packages = lib.mapAttrs' (n: lib.nameValuePair "package-${n}") self.packages.${system};
          devShells = lib.mapAttrs' (n: lib.nameValuePair "devShell-${n}") self.devShells.${system};
        in
        {
          formatting = (treefmtFor system).check self;
          golangci-lint = pkgs.callPackage ./nix/golangci-lint.nix {
            inherit (self.packages.${system}) gitea-mq;
          };
        }
        // lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          nixos-test = pkgs.callPackage ./nix/test.nix {
            inherit self;
            forge = "gitea";
          };
          nixos-test-forgejo = pkgs.callPackage ./nix/test.nix {
            inherit self;
            forge = "forgejo";
          };
        }
        // packages
        // devShells
      );
    };
}

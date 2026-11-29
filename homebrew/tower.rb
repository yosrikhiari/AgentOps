class Tower < Formula
  desc "LLM ops gateway: routing, evals, GPU telemetry, workflows"
  homepage "https://github.com/AgentOps/tower"
  version "1.1.0"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/AgentOps/tower/releases/download/v1.1.0/tower-v1.1.0-darwin-arm64"
      sha256 "8555202741d3b6884e5bd1be01b04c63359c690e1abe877d8bce08a8a255080f"
    end
    on_intel do
      url "https://github.com/AgentOps/tower/releases/download/v1.1.0/tower-v1.1.0-darwin-amd64"
      sha256 "2779e25669101272a81c36ff0af8d34cfb9dd3cc14b3af84c034fefb6aa47622"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/AgentOps/tower/releases/download/v1.1.0/tower-v1.1.0-linux-arm64"
      sha256 "70db0e2e4ad6081675c47ffda623c5f7f7792a8e0888b318eb0afced2d5a6ade"
    end
    on_intel do
      url "https://github.com/AgentOps/tower/releases/download/v1.1.0/tower-v1.1.0-linux-amd64"
      sha256 "5864c9fa546e8200392942e8fb799f6a06b3564a5dddd82797b4252a2a7b03b6"
    end
  end

  def install
    bin.install "tower-v#{version}-#{OS.kernel_name.downcase}-#{Hardware::CPU.arm? ? 'arm64' : 'amd64'}" => "tower"
  end

  test do
    assert_match "Tower", shell_output("#{bin}/tower --version")
  end
end

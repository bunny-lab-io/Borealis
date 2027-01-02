"""Protected image entry only. No environment selector or public fallback."""

from .worker import run_authenticated_worker


if __name__ == "__main__":
    run_authenticated_worker()

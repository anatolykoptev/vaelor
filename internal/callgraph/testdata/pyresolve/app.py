import json
import os

import numpy as np

import utils
import utils as helpers
from sub import arrays


def dumps(obj):
    # Wraps the stdlib: json.dumps is NOT this module's dumps.
    return json.dumps(obj)


def helper():
    return 1


class Codec:
    def dumps(self, obj):
        return json.dumps(obj)


class Other:
    def helper(self):
        return 3


class Service:
    def helper(self):
        return 2

    def run(self):
        self.helper()
        helper()
        self.client.send()


def main():
    json.dumps({})
    os.path.join("a", "b")
    np.array([1])
    arrays.array([1])
    utils.util_fn()
    helpers.util_fn()
    helper()


class Journal:
    def append(self, value):
        return value

    def record(self, value):
        self.append(value)


def collect(value):
    items = []
    items.append(value)
    return items

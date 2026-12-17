from invoke.collection import Collection

from tasks.schema.add_setting import add_setting
from tasks.schema.generate import codegen, codegen_snapshot, compress, produce_embedded, produce_jsonschema
from tasks.schema.lint import lint as lint_task
from tasks.schema.locate import locate as locate_task
from tasks.schema.review import post_review_comments
from tasks.schema.review import review as review_task
from tasks.schema.template import template, template_all
from tasks.schema.validation import add_validation

collection = Collection()
collection.add_task(add_setting)
collection.add_task(codegen)
collection.add_task(codegen_snapshot)
collection.add_task(lint_task)
collection.add_task(compress)
collection.add_task(template)
collection.add_task(template_all)
collection.add_task(locate_task)
collection.add_task(produce_embedded)
collection.add_task(produce_jsonschema)
collection.add_task(add_validation)
collection.add_task(review_task)
collection.add_task(post_review_comments)

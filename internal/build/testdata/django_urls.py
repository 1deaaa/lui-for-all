from django.urls import path, re_path
from . import views

urlpatterns = [
    path("orders/", views.order_list),
    re_path(r"^orders/(?P<pk>[0-9]+)/$", views.order_detail),
]
